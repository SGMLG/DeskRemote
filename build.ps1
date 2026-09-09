# DeskRemote 1-Click Local Build Script
param(
    [switch]$NoUpx
)

$ErrorActionPreference = "Stop"
$ProgressPreference = "SilentlyContinue"

$DistDir = Join-Path $PSScriptRoot "dist"
if (-not (Test-Path $DistDir)) {
    New-Item -ItemType Directory -Path $DistDir -Force | Out-Null
}

# 1. cloudflared.exe
$targetCloudflared = Join-Path $DistDir "cloudflared.exe"
$localCloudflared = Join-Path $PSScriptRoot "cloudflared.exe"

if (Test-Path $localCloudflared) {
    Write-Host ">>> [1/4] Using local cloudflared.exe..." -ForegroundColor Green
    Copy-Item $localCloudflared -Destination $targetCloudflared -Force
} elseif (-not (Test-Path $targetCloudflared)) {
    Write-Host ">>> [1/4] Downloading cloudflared.exe..." -ForegroundColor Cyan
    Invoke-WebRequest -Uri "https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-windows-amd64.exe" -OutFile $targetCloudflared
} else {
    Write-Host ">>> [1/4] Existing cloudflared.exe found in dist." -ForegroundColor Green
}

# 2. ffmpeg.exe
$targetFfmpeg = Join-Path $DistDir "ffmpeg.exe"
$localFfmpeg = Join-Path $PSScriptRoot "ffmpeg.exe"

if (Test-Path $localFfmpeg) {
    Write-Host ">>> [2/4] Using local ffmpeg.exe..." -ForegroundColor Green
    Copy-Item $localFfmpeg -Destination $targetFfmpeg -Force
} elseif (-not (Test-Path $targetFfmpeg)) {
    Write-Host ">>> [2/4] Downloading ffmpeg.exe..." -ForegroundColor Cyan
    $ffmpegZip = "$env:TEMP\ffmpeg_temp.zip"
    Invoke-WebRequest -Uri "https://www.gyan.dev/ffmpeg/builds/ffmpeg-release-essentials.zip" -OutFile $ffmpegZip
    Expand-Archive -Path $ffmpegZip -DestinationPath "$env:TEMP\ffmpeg_extracted" -Force
    $ffmpegExe = (Get-ChildItem -Path "$env:TEMP\ffmpeg_extracted" -Filter "ffmpeg.exe" -Recurse).FullName
    Copy-Item $ffmpegExe -Destination $targetFfmpeg -Force
    Remove-Item $ffmpegZip, "$env:TEMP\ffmpeg_extracted" -Recurse -Force -ErrorAction SilentlyContinue
} else {
    Write-Host ">>> [2/4] Existing ffmpeg.exe found in dist." -ForegroundColor Green
}

# 3. Compile DeskRemote.exe
Write-Host ">>> [3/4] Compiling DeskRemote.exe..." -ForegroundColor Cyan
$manifestSource = Join-Path $PSScriptRoot "DeskRemote.exe.manifest"
$rsrcExe = Join-Path $env:USERPROFILE "go\bin\rsrc.exe"
if (-not (Test-Path $rsrcExe)) {
    $rsrcCmd = Get-Command rsrc.exe -ErrorAction SilentlyContinue
    if ($rsrcCmd) { $rsrcExe = $rsrcCmd.Source }
}
if ((Test-Path $rsrcExe) -and (Test-Path $manifestSource)) {
    Write-Host ">>> Embedding manifest into rsrc.syso..." -ForegroundColor Cyan
    & $rsrcExe -manifest $manifestSource -arch amd64 -o (Join-Path $PSScriptRoot "rsrc.syso")
}
go build -ldflags "-H=windowsgui -s -w" -o "$DistDir\DeskRemote.exe" .
# Clean up rsrc.syso so that unit tests can run without elevation prompt
Remove-Item (Join-Path $PSScriptRoot "rsrc.syso") -Force -ErrorAction SilentlyContinue
# Clean up loose manifest in dist to avoid ERROR_NOT_SUPPORTED (50)
$distManifest = Join-Path $DistDir "DeskRemote.exe.manifest"
if (Test-Path $distManifest) {
    Remove-Item -Force $distManifest
}

# 4. Optional UPX Compression for Ultra-Light Distribution
if (-not $NoUpx) {
    Write-Host ">>> [4/5] Compressing binaries with UPX (-9)..." -ForegroundColor Cyan
    $upxCmd = Get-Command upx.exe -ErrorAction SilentlyContinue
    $upxExe = $null
    if ($upxCmd) {
        $upxExe = $upxCmd.Source
    } else {
        $upxDir = "$env:TEMP\upx_build_tool"
        $cachedUpx = Get-ChildItem -Path $upxDir -Filter "upx.exe" -Recurse -ErrorAction SilentlyContinue | Select-Object -First 1
        if ($cachedUpx) {
            $upxExe = $cachedUpx.FullName
        } else {
            Write-Host ">>> Downloading portable UPX 5.0.0..." -ForegroundColor Cyan
            $upxZip = "$env:TEMP\upx_temp.zip"
            Invoke-WebRequest -Uri "https://github.com/upx/upx/releases/download/v5.0.0/upx-5.0.0-win64.zip" -OutFile $upxZip
            Expand-Archive -Path $upxZip -DestinationPath $upxDir -Force
            Remove-Item $upxZip -Force -ErrorAction SilentlyContinue
            $upxExe = (Get-ChildItem -Path $upxDir -Filter "upx.exe" -Recurse).FullName
        }
    }

    if ($upxExe -and (Test-Path $upxExe)) {
        foreach ($bin in @("DeskRemote.exe", "cloudflared.exe", "ffmpeg.exe")) {
            $binPath = Join-Path $DistDir $bin
            if (Test-Path $binPath) {
                Write-Host ">>> Packing $bin with UPX..." -ForegroundColor Cyan
                & $upxExe -9 $binPath
            }
        }
    } else {
        Write-Host ">>> UPX not found, skipping compression step." -ForegroundColor Yellow
    }
}

# 5. Release ZIP
Write-Host ">>> [5/5] Creating Release ZIP..." -ForegroundColor Cyan
$version = Get-Content (Join-Path $PSScriptRoot "VERSION") -ErrorAction SilentlyContinue
if (-not $version) { $version = "1.4.0" }
$zipName = "DeskRemote-v$version-Windows-x64.zip"
$zipPath = Join-Path $PSScriptRoot $zipName
if (Test-Path $zipPath) { Remove-Item -Force $zipPath }
Compress-Archive -Path "$DistDir\*" -DestinationPath $zipPath -Force

Write-Host ">>> Build successful! Created $zipName" -ForegroundColor Green

