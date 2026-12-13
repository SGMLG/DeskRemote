# ==============================================================================
# DeskRemote: Automated Production Deployment Script (C:\Program Files\DeskRemote)
# ==============================================================================
param(
    [switch]$Rebuild,
    [switch]$Uninstall,
    [switch]$NoStart,
    [switch]$OverwriteConfig
)

$ErrorActionPreference = "Stop"
$ProgressPreference = "SilentlyContinue"

# 1. Check Administrator Privileges (required for Program Files and SCM)
$isAdmin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if (-not $isAdmin) {
    Write-Host ">>> Requesting Administrator privileges for deployment into Program Files..." -ForegroundColor Yellow
    $argList = @("-ExecutionPolicy", "Bypass", "-File", "`"$PSCommandPath`"")
    if ($Rebuild) { $argList += "-Rebuild" }
    if ($Uninstall) { $argList += "-Uninstall" }
    if ($NoStart) { $argList += "-NoStart" }
    if ($OverwriteConfig) { $argList += "-OverwriteConfig" }
    Start-Process powershell -Verb RunAs -ArgumentList ($argList -join ' ')
    exit
}

$SourceDir = Split-Path -Parent $PSScriptRoot
$TargetDir = "C:\Program Files\DeskRemote"
$ServiceName = "DeskRemoteService"

Write-Host "=================================================================" -ForegroundColor Cyan
Write-Host "   DeskRemote - Production Deployment Tool                       " -ForegroundColor Cyan
Write-Host "=================================================================" -ForegroundColor Cyan

# --- Uninstall mode ---
if ($Uninstall) {
    Write-Host ">>> [1/3] Stopping service $ServiceName..." -ForegroundColor Yellow
    Stop-Service -Name $ServiceName -Force -ErrorAction SilentlyContinue
    Start-Sleep -Seconds 1

    $installedExe = Join-Path $TargetDir "DeskRemote.exe"
    if (Test-Path $installedExe) {
        Write-Host ">>> [2/3] Removing service from Windows SCM..." -ForegroundColor Yellow
        & $installedExe --service uninstall
    }

    Write-Host ">>> [3/3] Cleaning up directory $TargetDir..." -ForegroundColor Yellow
    Get-Process -Name "DeskRemote", "ffmpeg", "cloudflared" -ErrorAction SilentlyContinue |
        Where-Object { $_.Path -and $_.Path.StartsWith($TargetDir, [System.StringComparison]::OrdinalIgnoreCase) } |
        Stop-Process -Force -ErrorAction SilentlyContinue

    Start-Sleep -Seconds 1
    if (Test-Path $TargetDir) {
        Remove-Item -Path $TargetDir -Recurse -Force -ErrorAction SilentlyContinue
    }
    Write-Host ">>> DeskRemote service and files successfully removed from Program Files." -ForegroundColor Green
    exit
}

# 2. Check running services and processes
Write-Host ">>> [1/5] Checking existing services and processes..." -ForegroundColor Cyan
& sc.exe failure $ServiceName 'actions=""' | Out-Null
& taskkill /F /IM "DeskRemote.exe" 2>$null | Out-Null
Start-Sleep -Milliseconds 500

$svc = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
if ($svc -and $svc.Status -eq "Running") {
    Stop-Service -Name $ServiceName -Force -ErrorAction SilentlyContinue
}

# 3. Compile fresh binary if requested or missing
$sourceExe = Join-Path $SourceDir "deskremote.exe"
if ($Rebuild -or (-not (Test-Path $sourceExe))) {
    Write-Host ">>> [2/5] Compiling release DeskRemote.exe (-H=windowsgui -s -w)..." -ForegroundColor Cyan
    Push-Location $SourceDir
    try {
        go build -ldflags "-H=windowsgui -s -w" -o "deskremote.exe" ./cmd/deskremote
        Write-Host ">>> Compilation successful!" -ForegroundColor Green
    } finally {
        Pop-Location
    }
} else {
    Write-Host ">>> [2/5] Using existing binary: deskremote.exe" -ForegroundColor Green
}

$ffmpegSrc = Join-Path $SourceDir "ffmpeg.exe"
$cloudflaredSrc = Join-Path $SourceDir "cloudflared.exe"

if (-not (Test-Path $ffmpegSrc)) {
    $distFfmpeg = Join-Path $SourceDir "dist\ffmpeg.exe"
    if (Test-Path $distFfmpeg) { $ffmpegSrc = $distFfmpeg }
    else { throw "ffmpeg.exe not found in $SourceDir or dist\. Please run build.ps1." }
}

if (-not (Test-Path $cloudflaredSrc)) {
    $distCloudflared = Join-Path $SourceDir "dist\cloudflared.exe"
    if (Test-Path $distCloudflared) { $cloudflaredSrc = $distCloudflared }
    else { throw "cloudflared.exe not found in $SourceDir or dist\. Please run build.ps1." }
}

# 4. Deploy files to Program Files
Write-Host ">>> [3/5] Deploying files to $TargetDir..." -ForegroundColor Cyan
if (-not (Test-Path $TargetDir)) {
    New-Item -ItemType Directory -Path $TargetDir -Force | Out-Null
}

$targetExe = Join-Path $TargetDir "DeskRemote.exe"
Copy-Item -Path $sourceExe -Destination $targetExe -Force
Write-Host "  [+] DeskRemote.exe copied" -ForegroundColor Green

Copy-Item -Path $ffmpegSrc -Destination (Join-Path $TargetDir "ffmpeg.exe") -Force
Write-Host "  [+] ffmpeg.exe copied" -ForegroundColor Green

Copy-Item -Path $cloudflaredSrc -Destination (Join-Path $TargetDir "cloudflared.exe") -Force
Write-Host "  [+] cloudflared.exe copied" -ForegroundColor Green

$sourceConfig = Join-Path $SourceDir "config.json"
$targetConfig = Join-Path $TargetDir "config.json"
if (Test-Path $sourceConfig) {
    if ((-not (Test-Path $targetConfig)) -or $OverwriteConfig) {
        Copy-Item -Path $sourceConfig -Destination $targetConfig -Force
        Write-Host "  [+] config.json copied" -ForegroundColor Green
    } else {
        Write-Host "  [*] config.json already exists in target directory (preserved)" -ForegroundColor Yellow
    }
}

# 5. Service registration and start
Write-Host ">>> [4/5] Registering Windows Service ($ServiceName)..." -ForegroundColor Cyan
Push-Location $TargetDir
try {
    & .\DeskRemote.exe --service install
} catch {
    Write-Host "  [*] Service registration updated." -ForegroundColor Yellow
} finally {
    Pop-Location
}

Write-Host ">>> Configuring required service privileges (SeTcbPrivilege, SeAssignPrimaryTokenPrivilege)..." -ForegroundColor Cyan
& sc.exe privs $ServiceName SeTcbPrivilege/SeAssignPrimaryTokenPrivilege/SeIncreaseQuotaPrivilege/SeDebugPrivilege/SeShutdownPrivilege | Out-Null


if (-not $NoStart) {
    Write-Host ">>> [5/5] Starting service DeskRemoteService..." -ForegroundColor Cyan
    Push-Location $TargetDir
    try {
        & .\DeskRemote.exe --service start
        Start-Sleep -Seconds 1
        & .\DeskRemote.exe --service status
    } finally {
        Pop-Location
    }
} else {
    Write-Host ">>> [5/5] Service start skipped (-NoStart)" -ForegroundColor Yellow
}

Write-Host "=================================================================" -ForegroundColor Green
Write-Host "   DEPLOYMENT COMPLETED SUCCESSFULLY!                            " -ForegroundColor Green
Write-Host "=================================================================" -ForegroundColor Green
Write-Host "Installation path: $TargetDir" -ForegroundColor White
Write-Host "Log file         : $TargetDir\deskremote.log" -ForegroundColor White
Write-Host ""
Write-Host "Manage service via Administrator PowerShell:" -ForegroundColor Cyan
Write-Host "  Get-Service $ServiceName           # Check status" -ForegroundColor Gray
Write-Host "  Restart-Service $ServiceName       # Restart service" -ForegroundColor Gray
Write-Host "  Stop-Service $ServiceName          # Stop service" -ForegroundColor Gray
Write-Host "  Get-Content `"$TargetDir\deskremote.log`" -Tail 30 -Wait  # View logs" -ForegroundColor Gray
Write-Host "=================================================================" -ForegroundColor Green
