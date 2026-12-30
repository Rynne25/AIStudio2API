param(
    [ValidateSet("Bootstrap", "Deploy", "Rollback", "Status")]
    [string]$Mode = "Deploy",
    [string]$RuntimeDir = $(if ($env:AISTUDIO2API_RUNTIME_DIR) { $env:AISTUDIO2API_RUNTIME_DIR } else { Join-Path (Split-Path $PSScriptRoot -Parent) "runtime-bluegreen" }),
    [string]$NewBinary = $(Join-Path (Split-Path $PSScriptRoot -Parent) "dist\bin\aistudio2api-antigravity.exe"),
    [string]$SwitcherBinary = $(Join-Path (Split-Path $PSScriptRoot -Parent) "dist\bin\aistudio-switch.exe"),
    [int]$HealthTimeoutSec = 30,
    [int]$DrainTimeoutSec = 120
)

$ErrorActionPreference = "Stop"

$switchAdmin = "http://127.0.0.1:2049"
$slots = @{
    a = @{ Exe = "$RuntimeDir\aistudio2api-a.exe"; Http = "127.0.0.1:2148"; Tls = "127.0.0.1:2443"; Preview = "127.0.0.1:2150" }
    b = @{ Exe = "$RuntimeDir\aistudio2api-b.exe"; Http = "127.0.0.1:2149"; Tls = "127.0.0.1:2444"; Preview = "127.0.0.1:2151" }
}

function Get-SwitcherStatus {
    return Invoke-RestMethod -Uri "$switchAdmin/status" -TimeoutSec 3
}

function Wait-SlotReady([string]$SlotName, [int]$TimeoutSec) {
    $cfg = $slots[$SlotName]
    $deadline = (Get-Date).AddSeconds($TimeoutSec)
    while ((Get-Date) -lt $deadline) {
        try {
            $h = Invoke-RestMethod -Uri "http://$($cfg.Http)/health" -TimeoutSec 2
            $tHost, $tPort = $cfg.Tls -split ":"
            $tcp = New-Object Net.Sockets.TcpClient
            $tcp.Connect($tHost, [int]$tPort)
            $tcp.Dispose()
            if ($h.status -eq "ok") { return $true }
        } catch {}
        Start-Sleep -Seconds 1
    }
    return $false
}

function Start-Slot([string]$SlotName, [string]$SourceExe) {
    $cfg = $slots[$SlotName]
    # Stop stale process on this inactive slot only (never touch the active slot).
    Get-CimInstance Win32_Process | Where-Object { $_.ExecutablePath -eq $cfg.Exe } | ForEach-Object {
        Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue
    }
    Start-Sleep -Milliseconds 500
    if ($SourceExe -and (Test-Path $SourceExe)) {
        Copy-Item $SourceExe $cfg.Exe -Force
    }
    if (-not (Test-Path $cfg.Exe)) {
        throw "Slot binary missing: $($cfg.Exe)"
    }
    $cmd = "cmd.exe /s /c `"set LISTEN_ADDR=$($cfg.Http)&& set PREVIEW_LISTEN_ADDR=$($cfg.Preview)&& set ANTIGRAVITY_MITM_ENABLED=true&& set ANTIGRAVITY_MITM_LISTEN=$($cfg.Tls)&& set ANTIGRAVITY_MITM_HOSTS_AUTO=false&& `"$($cfg.Exe)`" -open-ui=false`""
    $startup = New-CimInstance -ClassName Win32_ProcessStartup -ClientOnly -Property @{ ShowWindow = [uint16]0 }
    $res = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{
        CommandLine               = $cmd
        CurrentDirectory          = $RuntimeDir
        ProcessStartupInformation = $startup
    }
    if ($res.ReturnValue -ne 0) {
        throw "Failed to launch slot $SlotName (ReturnValue=$($res.ReturnValue))"
    }
    Write-Host "Launched slot $SlotName (PID=$($res.ProcessId)) on HTTP=$($cfg.Http) TLS=$($cfg.Tls)"
}

function Wait-SlotDrain([string]$SlotName, [int]$TimeoutSec) {
    $deadline = (Get-Date).AddSeconds($TimeoutSec)
    while ((Get-Date) -lt $deadline) {
        $d = Invoke-RestMethod -Uri "$switchAdmin/drain?slot=$SlotName" -TimeoutSec 3
        Write-Host "Draining slot ${SlotName}: active=$($d.totalActive) (http=$($d.httpActive), tls=$($d.tlsActive))"
        if ($d.drained) { return $true }
        Start-Sleep -Seconds 2
    }
    return $false
}

function Stop-Slot([string]$SlotName) {
    $cfg = $slots[$SlotName]
    Get-CimInstance Win32_Process | Where-Object { $_.ExecutablePath -eq $cfg.Exe } | ForEach-Object {
        Write-Host "Stopping drained slot $SlotName (PID=$($_.ProcessId))"
        Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue
    }
}

switch ($Mode) {
    "Status" {
        Get-SwitcherStatus | ConvertTo-Json -Depth 5
    }
    "Bootstrap" {
        Write-Host "Bootstrapping blue-green switcher + slot A (run this ONLY during a quiet moment between chats)..."
        if (-not (Test-Path $SwitcherBinary)) { throw "Switcher binary not found: $SwitcherBinary" }
        Copy-Item $SwitcherBinary "$RuntimeDir\aistudio-switch.exe" -Force

        # Stage and start slot A on alternate internal ports BEFORE touching live :2048/:443.
        Start-Slot "a" $NewBinary
        if (-not (Wait-SlotReady "a" $HealthTimeoutSec)) {
            Stop-Slot "a"
            throw "Slot A failed health check; live process untouched."
        }

        # Brief single-time handoff of :2048 and :443 from monolithic exe to switcher.
        Get-CimInstance Win32_Process | Where-Object { $_.ExecutablePath -eq "$RuntimeDir\aistudio2api.exe" } | ForEach-Object {
            Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue
        }
        Start-Sleep -Seconds 1
        $swCmd = "`"$RuntimeDir\aistudio-switch.exe`" -initial-slot=a -http-listen=127.0.0.1:2048 -tls-listen=:443 -admin-listen=127.0.0.1:2049 -runtime-dir=`"$RuntimeDir`" -watch-binary=`"$NewBinary`" -log-file=`"$RuntimeDir\runtime\logs\aistudio-switch.log`""
        $startup = New-CimInstance -ClassName Win32_ProcessStartup -ClientOnly -Property @{ ShowWindow = [uint16]0 }
        $res = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{
            CommandLine               = $swCmd
            CurrentDirectory          = $RuntimeDir
            ProcessStartupInformation = $startup
        }
        if ($res.ReturnValue -ne 0) { throw "Failed to start switcher: $($res.ReturnValue)" }

        # Ensure hosts marker block exists and includes all intercepted hosts.
        $hostsPath = "$env:SystemRoot\System32\drivers\etc\hosts"
        $hostsNow = Get-Content $hostsPath -Raw -ErrorAction SilentlyContinue
        if ($null -eq $hostsNow) { $hostsNow = "" }
        $needBlock = ($hostsNow -notmatch '# AIStudio2API-MITM-START') -or ($hostsNow -notmatch 'www\.googleapis\.com')
        if ($needBlock) {
            $cleaned = $hostsNow -replace '(?s)\r?\n?# AIStudio2API-MITM-START.*?# AIStudio2API-MITM-END\r?\n?', "`r`n"
            $block = "`r`n# AIStudio2API-MITM-START`r`n127.0.0.1 daily-cloudcode-pa.googleapis.com`r`n::1 daily-cloudcode-pa.googleapis.com`r`n127.0.0.1 cloudcode-pa.googleapis.com`r`n::1 cloudcode-pa.googleapis.com`r`n127.0.0.1 www.googleapis.com`r`n::1 www.googleapis.com`r`n# AIStudio2API-MITM-END`r`n"
            [IO.File]::WriteAllText($hostsPath, ($cleaned.TrimEnd() + $block), (New-Object Text.UTF8Encoding $false))
            ipconfig /flushdns | Out-Null
        }
        Write-Host "Switcher live (PID=$($res.ProcessId)) pointing to slot A."
    }
    "Deploy" {
        $st = Get-SwitcherStatus
        $active = $st.activeSlot
        $target = if ($active -eq "a") { "b" } else { "a" }
        Write-Host "Zero-downtime deploy: active=$active -> target=$target"

        Start-Slot $target $NewBinary
        if (-not (Wait-SlotReady $target $HealthTimeoutSec)) {
            Stop-Slot $target
            throw "Target slot $target failed health check; active slot $active kept running!"
        }

        Invoke-RestMethod -Method Post -Uri "$switchAdmin/switch" -ContentType "application/json" -Body (@{ target = $target } | ConvertTo-Json) | Out-Null
        Write-Host "Switched NEW traffic to slot $target. Waiting for slot $active to drain..."

        $drained = Wait-SlotDrain $active $DrainTimeoutSec
        if ($drained) {
            Stop-Slot $active
            Write-Host "Deploy complete with ZERO dropped connections!"
        } else {
            Write-Warning "Slot $active still has open connections after ${DrainTimeoutSec}s; leaving it running so active chats are NOT dropped."
        }
    }
    "Rollback" {
        $st = Get-SwitcherStatus
        $active = $st.activeSlot
        $prev = if ($active -eq "a") { "b" } else { "a" }
        Write-Host "Rolling back: active=$active -> prev=$prev"
        if (-not (Wait-SlotReady $prev 5)) {
            Start-Slot $prev ""
            if (-not (Wait-SlotReady $prev $HealthTimeoutSec)) {
                throw "Rollback slot $prev is unhealthy."
            }
        }
        Invoke-RestMethod -Method Post -Uri "$switchAdmin/switch" -ContentType "application/json" -Body (@{ target = $prev } | ConvertTo-Json) | Out-Null
        Write-Host "Rolled back NEW traffic to slot $prev."
    }
}
