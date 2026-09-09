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
)

// initGlobalJobObject initializes a Windows Job Object configured with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE.
// Any process assigned to this job will be forcefully terminated by the Windows kernel
// if the parent process exits or crashes.
func initGlobalJobObject() windows.Handle {
	jobOnce.Do(func() {
		hJob, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			logToFile(fmt.Sprintf("[Job] CreateJobObject error: %v", err))
			return
		}

		var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE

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
		logToFile("[Job] Windows Job Object успешно инициализирован (KILL_ON_JOB_CLOSE)")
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
