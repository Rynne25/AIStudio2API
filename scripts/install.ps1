#!/usr/bin/env pwsh
#Requires -Version 5.1
<#
.SYNOPSIS
    Quick installer / updater for Rynne25/AIStudio2API on Windows (amd64).
.DESCRIPTION
    Downloads the latest (or specified) release from GitHub, extracts it to -InstallDir,
    preserves existing data (.env, auth/, runtime/), optionally creates a Desktop shortcut
    and launches the app.
.EXAMPLE
    irm https://raw.githubusercontent.com/Rynne25/AIStudio2API/main/scripts/install.ps1 | iex
.EXAMPLE
    $env:AISTUDIO2API_DIR = "D:\Apps\AIStudio2API"; irm https://raw.githubusercontent.com/Rynne25/AIStudio2API/main/scripts/install.ps1 | iex
#>
param(
    [string]$Repo = $(if ($env:AISTUDIO2API_REPO) { $env:AISTUDIO2API_REPO } else { "Rynne25/AIStudio2API" }),
    [string]$Tag = $(if ($env:AISTUDIO2API_TAG) { $env:AISTUDIO2API_TAG } else { "latest" }),
    [string]$InstallDir = $(if ($env:AISTUDIO2API_DIR) { $env:AISTUDIO2API_DIR } else { Join-Path $env:LOCALAPPDATA "Programs\AIStudio2API" }),
    [switch]$NoLaunch,
    [switch]$NoShortcut
)

$ErrorActionPreference = "Stop"
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12

if ($env:AISTUDIO2API_NO_LAUNCH -match '^(1|true|yes)$') { $NoLaunch = $true }
if ($env:AISTUDIO2API_NO_SHORTCUT -match '^(1|true|yes)$') { $NoShortcut = $true }

function Write-Step([string]$Msg) {
    Write-Host "[AIStudio2API] $Msg" -ForegroundColor Cyan
}

function Get-HostArch {
    $arch = $env:PROCESSOR_ARCHITECTURE
    if ($env:PROCESSOR_ARCHITEW6432) { $arch = $env:PROCESSOR_ARCHITEW6432 }
    switch ($arch.ToUpperInvariant()) {
        "AMD64" { return "amd64" }
        "ARM64" { return "amd64" } # Windows release currently ships amd64 (runs under emulation on ARM64)
        default { throw "Unsupported Windows architecture: $arch" }
    }
}

$arch = Get-HostArch
$headers = @{ "User-Agent" = "AIStudio2API-Installer" }

$apiUrl = if ($Tag -eq "latest") {
    "https://api.github.com/repos/$Repo/releases/latest"
} else {
    "https://api.github.com/repos/$Repo/releases/tags/$Tag"
}

Write-Step "Fetching release metadata from $Repo ($Tag)..."
$release = Invoke-RestMethod -Uri $apiUrl -Headers $headers -TimeoutSec 30
$version = $release.tag_name
if (-not $version) { throw "Could not resolve release tag from $apiUrl" }

$assetName = "aistudio2api-$version-windows-$arch.zip"
$asset = $release.assets | Where-Object { $_.name -eq $assetName } | Select-Object -First 1
if (-not $asset) {
    $asset = $release.assets | Where-Object { $_.name -like "*windows-$arch.zip" } | Select-Object -First 1
}
if (-not $asset) {
    throw "No Windows release zip found for $version in $Repo"
}

$tempRoot = Join-Path ([IO.Path]::GetTempPath()) ("aistudio2api-install-" + [Guid]::NewGuid().ToString("N"))
$zipPath = Join-Path $tempRoot $asset.name
$extractDir = Join-Path $tempRoot "extract"

try {
    New-Item -ItemType Directory -Force -Path $tempRoot | Out-Null
    Write-Step "Downloading $($asset.name) ($([math]::Round($asset.size / 1MB, 1)) MB)..."
    $prevProgress = $ProgressPreference
    $ProgressPreference = "SilentlyContinue"
    try {
        Invoke-WebRequest -Uri $asset.browser_download_url -OutFile $zipPath -Headers $headers -TimeoutSec 300
    } finally {
        $ProgressPreference = $prevProgress
    }

    if ($asset.digest -and $asset.digest -match '^sha256:([0-9a-fA-F]{64})$') {
        $expected = $Matches[1].ToLowerInvariant()
        $sha = [Security.Cryptography.SHA256]::Create()
        $fs = [IO.File]::OpenRead($zipPath)
        try {
            $actual = ([BitConverter]::ToString($sha.ComputeHash($fs))).Replace("-", "").ToLowerInvariant()
        } finally {
            $fs.Dispose()
            $sha.Dispose()
        }
        if ($actual -ne $expected) {
            throw "SHA-256 mismatch for $($asset.name): expected $expected, got $actual"
        }
        Write-Step "SHA-256 verified."
    }

    Write-Step "Extracting package..."
    New-Item -ItemType Directory -Force -Path $extractDir | Out-Null
    Expand-Archive -LiteralPath $zipPath -DestinationPath $extractDir -Force

    $newExe = Get-ChildItem -Path $extractDir -Filter "aistudio2api.exe" -Recurse | Select-Object -First 1
    if (-not $newExe) {
        throw "aistudio2api.exe not found inside $($asset.name)"
    }

    # Stop running instance inside the target directory before replacing the exe.
    New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
    $targetExe = Join-Path $InstallDir "aistudio2api.exe"
    $running = Get-Process -Name "aistudio2api" -ErrorAction SilentlyContinue | Where-Object {
        try { $_.Path -and ([IO.Path]::GetFullPath($_.Path) -ieq [IO.Path]::GetFullPath($targetExe)) } catch { $false }
    }
    if ($running) {
        Write-Step "Stopping existing AIStudio2API in $InstallDir..."
        $running | Stop-Process -Force
        Start-Sleep -Seconds 1
    }

    Copy-Item -LiteralPath $newExe.FullName -Destination $targetExe -Force

    # Seed complete default .env on first install if absent (never overwrite user config).
    # Note: Installer .env explicitly enables FIRST_EVENT_HEDGE=auto, FIRST_EVENT_TIMEOUT=75,
    # and ANTIGRAVITY_MITM_* for the out-of-the-box desktop/Antigravity MITM workflow,
    # overriding the Go binary's conservative standalone API-only defaults.
    $envPath = Join-Path $InstallDir ".env"
    if (-not (Test-Path -LiteralPath $envPath)) {
        $seedEnv = @(
            "AISTUDIO_AUTH_STATES=auth"
            "LISTEN_ADDR=127.0.0.1:2048"
            "PREVIEW_LISTEN_ADDR=127.0.0.1:2050"
            "AUTO_START=true"
            "LOG_FILE=true"
            "DISCOVER_HIDDEN_MODELS=true"
            "FIRST_EVENT_HEDGE=auto"
            "FIRST_EVENT_TIMEOUT=75"
            "ANTIGRAVITY_MITM_ENABLED=true"
            "ANTIGRAVITY_MITM_LISTEN=:443"
            "ANTIGRAVITY_MITM_DIR=runtime/mitm"
            "ANTIGRAVITY_MITM_HOSTS_AUTO=true"
            "ANTIGRAVITY_MITM_FAILSAFE=true"
            "TOKEN_SAVER_ENABLED=true"
            "TOKEN_SAVER_CONFIG=runtime/token-saver/config.json"
        ) -join "`r`n"
        [IO.File]::WriteAllText($envPath, $seedEnv + "`r`n", (New-Object Text.UTF8Encoding $false))
    }

    # v0.4.4+ auto-seeds runtime/mitm/custom-models.json from DefaultCustomModels() in Go on startup.
    $mitmDir = Join-Path $InstallDir "runtime\mitm"

    if (-not $NoShortcut) {
        try {
            $desktop = [Environment]::GetFolderPath("Desktop")
            if ($desktop -and (Test-Path -LiteralPath $desktop)) {
                $lnkPath = Join-Path $desktop "AIStudio2API.lnk"
                $wsh = New-Object -ComObject WScript.Shell
                $sc = $wsh.CreateShortcut($lnkPath)
                $sc.TargetPath = $targetExe
                $sc.WorkingDirectory = $InstallDir
                $sc.Description = "AIStudio2API ($version)"
                $sc.Save()
                Write-Step "Desktop shortcut created: $lnkPath"
            }
        } catch {
            Write-Warning "Could not create desktop shortcut: $($_.Exception.Message)"
        }
    }

    Write-Step "Installed AIStudio2API $version to: $InstallDir"
    Write-Host "  Executable : $targetExe"
    Write-Host "  Config     : $envPath"
    Write-Host "  Models     : $mitmDir\custom-models.json (auto-seeded on first run)"
    Write-Host "  UI / API   : http://127.0.0.1:2048"
    Write-Host "  Next step  : Run as Administrator to bind :443, update hosts, and trust runtime\mitm\rootCA.crt"
    Write-Host "               (certutil -addstore -f Root `"$mitmDir\rootCA.crt`")"

    if (-not $NoLaunch) {
        Write-Step "Starting AIStudio2API..."
        Start-Process -FilePath $targetExe -WorkingDirectory $InstallDir | Out-Null
    }
} finally {
    if (Test-Path -LiteralPath $tempRoot) {
        Remove-Item -LiteralPath $tempRoot -Recurse -Force -ErrorAction SilentlyContinue
    }
}
