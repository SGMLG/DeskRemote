//go:build windows

package main

import (
	"fmt"
	"os"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	globalJobObject windows.Handle
	jobOnce         sync.Once

	winmm               = windows.NewLazySystemDLL("winmm.dll")
	procTimeBeginPeriod = winmm.NewProc("timeBeginPeriod")
	procTimeEndPeriod   = winmm.NewProc("timeEndPeriod")
)

// initSystemTimerResolution switches the Windows system timer resolution to 1ms
// and returns a cleanup function to restore the timer period on exit.
func initSystemTimerResolution() func() {
	r, _, _ := procTimeBeginPeriod.Call(1)
	if r == 0 { // TIMERR_NOERROR = 0
		logToFile("[Timer] Системный таймер Windows переключен в режим 1 мс (timeBeginPeriod)")
		return func() {
			procTimeEndPeriod.Call(1)
			logToFile("[Timer] Системный таймер Windows сброшен (timeEndPeriod)")
		}
	}
	logToFile(fmt.Sprintf("[Timer] Предупреждение: timeBeginPeriod(1) вернул статус %d", r))
	return func() {}
}

// setProcessAboveNormalPriority sets the current process priority to ABOVE_NORMAL_PRIORITY_CLASS.
func setProcessAboveNormalPriority() {
	err := windows.SetPriorityClass(windows.CurrentProcess(), windows.ABOVE_NORMAL_PRIORITY_CLASS)
	if err != nil {
		logToFile(fmt.Sprintf("[Priority] Предупреждение: не удалось повысить приоритет процесса DeskRemote: %v", err))
	} else {
		logToFile("[Priority] Приоритет процесса DeskRemote повышен до ABOVE_NORMAL_PRIORITY_CLASS")
	}
}

// initGlobalJobObject initializes a Windows Job Object configured with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
// and JOB_OBJECT_LIMIT_PRIORITY_CLASS (ABOVE_NORMAL_PRIORITY_CLASS).
// Any process assigned to this job will run at Above Normal priority and will be forcefully
// terminated by the Windows kernel if the parent process exits or crashes.
func initGlobalJobObject() windows.Handle {
	jobOnce.Do(func() {
		hJob, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			logToFile(fmt.Sprintf("[Job] CreateJobObject error: %v", err))
			return
		}

		var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_PRIORITY_CLASS
		info.BasicLimitInformation.PriorityClass = windows.ABOVE_NORMAL_PRIORITY_CLASS

		_, err = windows.SetInformationJobObject(
			hJob,
			windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)),
			uint32(unsafe.Sizeof(info)),
		)
		if err != nil {
			logToFile(fmt.Sprintf("[Job] SetInformationJobObject error: %v", err))
			_ = windows.CloseHandle(hJob)
			return
		}

		// Try assigning current process so that all children inherit the job object automatically
		_ = windows.AssignProcessToJobObject(hJob, windows.CurrentProcess())

		globalJobObject = hJob
		logToFile("[Job] Windows Job Object успешно инициализирован (KILL_ON_JOB_CLOSE | ABOVE_NORMAL_PRIORITY_CLASS)")
	})
	return globalJobObject
}

// assignProcessToJob assigns a running process to the global Job Object.
func assignProcessToJob(proc *os.Process) error {
	if proc == nil {
		return nil
	}
	hJob := initGlobalJobObject()
	if hJob == 0 {
		return nil
	}

	hProc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(proc.Pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(hProc)

	return windows.AssignProcessToJobObject(hJob, hProc)
}
