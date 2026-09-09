$isAdmin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if (-not $isAdmin) {
    Write-Host "Restarting launcher with Administrator privileges for elevated desktop access..." -ForegroundColor Yellow
    Start-Process powershell -Verb RunAs -ArgumentList "-ExecutionPolicy Bypass -File `"$PSCommandPath`""
    exit
}

Add-Type @"
using System;
using System.Runtime.InteropServices;
public class DeskLauncher {
    [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
    public struct STARTUPINFO {
        public int cb;
        public string lpReserved;
        public string lpDesktop;
        public string lpTitle;
        public int dwX;
        public int dwY;
        public int dwXSize;
        public int dwYSize;
        public int dwXCountChars;
        public int dwYCountChars;
        public int dwFillAttribute;
        public int dwFlags;
        public short wShowWindow;
        public short cbReserved2;
        public IntPtr lpReserved2;
        public IntPtr hStdInput;
        public IntPtr hStdOutput;
        public IntPtr hStdError;
    }

    [StructLayout(LayoutKind.Sequential)]
    public struct PROCESS_INFORMATION {
        public IntPtr hProcess;
        public IntPtr hThread;
        public int dwProcessId;
        public int dwThreadId;
    }

    [DllImport("kernel32.dll", SetLastError = true, CharSet = CharSet.Unicode)]
    public static extern bool CreateProcess(
        string lpApplicationName,
        string lpCommandLine,
        IntPtr lpProcessAttributes,
        IntPtr lpThreadAttributes,
        bool bInheritHandles,
        uint dwCreationFlags,
        IntPtr lpEnvironment,
        string lpCurrentDirectory,
        ref STARTUPINFO lpStartupInfo,
        out PROCESS_INFORMATION lpProcessInformation
    );

    [DllImport("kernel32.dll")]
    public static extern bool CloseHandle(IntPtr hObject);

    public static int Start(string exePath, string workDir) {
        STARTUPINFO si = new STARTUPINFO();
        si.cb = Marshal.SizeOf(si);
        si.lpDesktop = @"WinSta0\Default";

        PROCESS_INFORMATION pi = new PROCESS_INFORMATION();
        bool success = CreateProcess(null, "\"" + exePath + "\"", IntPtr.Zero, IntPtr.Zero, false, 0, IntPtr.Zero, workDir, ref si, out pi);
        if (!success) {
            return -Marshal.GetLastWin32Error();
        }
        int pid = pi.dwProcessId;
        CloseHandle(pi.hProcess);
        CloseHandle(pi.hThread);
        return pid;
    }
}
"@

Clear-Content "C:\DeskRemote\deskremote.log" -ErrorAction SilentlyContinue
Remove-Item "C:\DeskRemote\DeskRemote.exe.manifest" -Force -ErrorAction SilentlyContinue

$deskPid = [DeskLauncher]::Start("C:\DeskRemote\DeskRemote.exe", "C:\DeskRemote")
if ($deskPid -le 0) {
    Write-Host "CreateProcess returned error $(-$deskPid). Attempting elevated Start-Process fallback..." -ForegroundColor Yellow
    $proc = Start-Process -FilePath "C:\DeskRemote\DeskRemote.exe" -WorkingDirectory "C:\DeskRemote" -Verb RunAs -PassThru
    if ($proc) { $deskPid = $proc.Id }
}
Write-Host "Started DeskRemote with PID: $deskPid on WinSta0\Default"
if ($deskPid -gt 0) {
    Wait-Process -Id $deskPid
}
