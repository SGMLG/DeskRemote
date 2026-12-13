# DeskRemote 1-Click Local Build Script
param(
    [switch]$UseUpx,
    [switch]$NoUpx,
    [switch]$MakeZip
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
$manifestSource = Join-Path $PSScriptRoot "cmd\deskremote\DeskRemote.exe.manifest"
$rsrcExe = Join-Path $env:USERPROFILE "go\bin\rsrc.exe"
if (-not (Test-Path $rsrcExe)) {
    $rsrcCmd = Get-Command rsrc.exe -ErrorAction SilentlyContinue
    if ($rsrcCmd) { $rsrcExe = $rsrcCmd.Source }
}
$resourceFile = Join-Path $PSScriptRoot "cmd\deskremote\rsrc.syso"
try {
    if ((Test-Path $rsrcExe) -and (Test-Path $manifestSource)) {
        Write-Host ">>> Embedding manifest into rsrc.syso..." -ForegroundColor Cyan
        & $rsrcExe -manifest $manifestSource -arch amd64 -o $resourceFile
        if ($LASTEXITCODE -ne 0) { throw "rsrc failed with exit code $LASTEXITCODE" }
    }
    go build -ldflags "-H=windowsgui -s -w" -o "$DistDir\DeskRemote.exe" ./cmd/deskremote
    if ($LASTEXITCODE -ne 0) { throw "go build failed with exit code $LASTEXITCODE" }
} finally {
    # Keep generated resources out of the source tree and test builds.
    Remove-Item $resourceFile -Force -ErrorAction SilentlyContinue
}
# Clean up loose manifest in dist to avoid ERROR_NOT_SUPPORTED (50)
$distManifest = Join-Path $DistDir "DeskRemote.exe.manifest"
if (Test-Path $distManifest) {
    Remove-Item -Force $distManifest
}

# 4. Optional UPX Compression (disabled by default; opt-in via -UseUpx)
if ($UseUpx -and -not $NoUpx) {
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
                if ($LASTEXITCODE -ne 0) { throw "UPX failed for $bin with exit code $LASTEXITCODE" }
            }
        }
    } else {
        Write-Host ">>> UPX not found, skipping compression step." -ForegroundColor Yellow
    }
} else {
    Write-Host ">>> [4/5] Skipping UPX compression (use -UseUpx to pack binaries)." -ForegroundColor Yellow
}

# Record the exact toolchain and output hashes alongside the generated files.
$manifest = [System.Collections.Generic.List[string]]::new()
$manifest.Add("DeskRemote build manifest")
$manifest.Add("Version: $((Get-Content (Join-Path $PSScriptRoot 'VERSION') -Raw).Trim())")
$manifest.Add("Go: $(& go version)")
$manifest.Add("Built: $([DateTime]::UtcNow.ToString('yyyy-MM-ddTHH:mm:ssZ'))")
foreach ($name in @("DeskRemote.exe", "cloudflared.exe", "ffmpeg.exe")) {
    $path = Join-Path $DistDir $name
    if (Test-Path $path) { $manifest.Add("$name SHA256: $((Get-FileHash -Algorithm SHA256 -LiteralPath $path).Hash)") }
}
[System.IO.File]::WriteAllLines((Join-Path $DistDir "BUILD-MANIFEST.txt"), $manifest, [System.Text.UTF8Encoding]::new($false))

# 5. Release ZIP (Optional, strictly upon explicit request)
if ($MakeZip) {
    Write-Host ">>> [5/5] Creating Release ZIP..." -ForegroundColor Cyan
    $required = @("DeskRemote.exe", "cloudflared.exe", "ffmpeg.exe")
    foreach ($name in $required) {
        if (-not (Test-Path (Join-Path $DistDir $name))) { throw "Required release file is missing: $name" }
    }
    $versionPath = Join-Path $PSScriptRoot "VERSION"
    if (-not (Test-Path $versionPath)) { throw "VERSION file is missing" }
    $version = (Get-Content $versionPath -Raw).Trim()
    if (-not $version) { throw "VERSION file is empty" }
    $zipName = "DeskRemote-v$version-Windows-x64.zip"
    $zipPath = Join-Path $PSScriptRoot $zipName
    if (Test-Path $zipPath) { Remove-Item -Force $zipPath }
    $packageFiles = @(
        (Join-Path $DistDir "DeskRemote.exe"),
        (Join-Path $DistDir "cloudflared.exe"),
        (Join-Path $DistDir "ffmpeg.exe"),
        (Join-Path $DistDir "BUILD-MANIFEST.txt"),
        (Join-Path $PSScriptRoot "README.md"),
        (Join-Path $PSScriptRoot "LICENSE")
    )
    Compress-Archive -Path $packageFiles -DestinationPath $zipPath -Force
    Write-Host ">>> Release ZIP created: $zipName" -ForegroundColor Green
} else {
    Write-Host ">>> [5/5] Skipping Release ZIP packaging (use -MakeZip to package)." -ForegroundColor Yellow
}

Write-Host ">>> Build completed successfully in $DistDir" -ForegroundColor Green
