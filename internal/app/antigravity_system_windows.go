//go:build windows

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

func runHiddenPowerShell(ctx context.Context, script string) ([]byte, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ps := "powershell.exe"
	if _, err := exec.LookPath("pwsh.exe"); err == nil {
		ps = "pwsh.exe"
	}
	cmd := exec.CommandContext(cmdCtx, ps, "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail != "" {
			return stdout.Bytes(), fmt.Errorf("%w: %s", err, detail)
		}
		return stdout.Bytes(), err
	}
	return stdout.Bytes(), nil
}

func startupScriptPath() string {
	if raw := strings.TrimSpace(os.Getenv("AISTUDIO_STARTUP_SCRIPT")); raw != "" {
		return raw
	}
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), "start-bluegreen.ps1")
		if _, statErr := os.Stat(candidate); statErr == nil {
			return candidate
		}
	}
	cwd, err := os.Getwd()
	if err == nil {
		candidate := filepath.Join(cwd, "start-bluegreen.ps1")
		if _, statErr := os.Stat(candidate); statErr == nil {
			return candidate
		}
	}
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), "start-bluegreen.ps1")
	}
	return "start-bluegreen.ps1"
}

func psSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func queryAutoStartStatus(ctx context.Context, taskName string) api.AntigravityAutoStartStatus {
	script := fmt.Sprintf(`
$t = Get-ScheduledTask -TaskName %s -ErrorAction SilentlyContinue
if (-not $t) {
  @{ exists = $false; enabled = $false; elevated = $false } | ConvertTo-Json -Compress
} else {
  @{ exists = $true; enabled = ($t.State -ne 'Disabled'); elevated = ($t.Principal.RunLevel -eq 'Highest') } | ConvertTo-Json -Compress
}
`, psSingleQuote(taskName))
	out, err := runHiddenPowerShell(ctx, script)
	if err != nil {
		return api.AntigravityAutoStartStatus{
			Supported: true,
			TaskName:  taskName,
			Error:     err.Error(),
		}
	}
	var parsed struct {
		Exists   bool `json:"exists"`
		Enabled  bool `json:"enabled"`
		Elevated bool `json:"elevated"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &parsed); err != nil {
		return api.AntigravityAutoStartStatus{
			Supported: true,
			TaskName:  taskName,
			Error:     err.Error(),
		}
	}
	return api.AntigravityAutoStartStatus{
		Supported: true,
		Enabled:   parsed.Exists && parsed.Enabled,
		Elevated:  parsed.Exists && parsed.Elevated,
		TaskName:  taskName,
	}
}

func setAutoStartStatus(ctx context.Context, taskName string, enabled bool) (api.AntigravityAutoStartStatus, error) {
	if !enabled {
		script := fmt.Sprintf(`
$t = Get-ScheduledTask -TaskName %s -ErrorAction SilentlyContinue
if ($t) { Disable-ScheduledTask -TaskName %s | Out-Null }
`, psSingleQuote(taskName), psSingleQuote(taskName))
		if _, err := runHiddenPowerShell(ctx, script); err != nil {
			return queryAutoStartStatus(ctx, taskName), err
		}
		return queryAutoStartStatus(ctx, taskName), nil
	}

	startupScript := startupScriptPath()
	workDir := filepath.Dir(startupScript)
	script := fmt.Sprintf(`
$t = Get-ScheduledTask -TaskName %s -ErrorAction SilentlyContinue
if ($t) {
  if ($t.Principal.RunLevel -ne 'Highest') {
    $p = New-ScheduledTaskPrincipal -UserId ([System.Security.Principal.WindowsIdentity]::GetCurrent().Name) -LogonType Interactive -RunLevel Highest
    Set-ScheduledTask -TaskName %s -Principal $p | Out-Null
  }
  Enable-ScheduledTask -TaskName %s | Out-Null
} else {
  $psExe = if (Get-Command pwsh.exe -ErrorAction SilentlyContinue) { 'pwsh.exe' } else { 'powershell.exe' }
  $action = New-ScheduledTaskAction -Execute $psExe -Argument ('-NoProfile -WindowStyle Hidden -ExecutionPolicy Bypass -File "' + %s + '"') -WorkingDirectory %s
  $trigger = New-ScheduledTaskTrigger -AtLogOn
  $principal = New-ScheduledTaskPrincipal -UserId ([System.Security.Principal.WindowsIdentity]::GetCurrent().Name) -LogonType Interactive -RunLevel Highest
  $settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit (New-TimeSpan -Seconds 0)
  Register-ScheduledTask -TaskName %s -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Force | Out-Null
}
`, psSingleQuote(taskName), psSingleQuote(taskName), psSingleQuote(taskName), psSingleQuote(startupScript), psSingleQuote(workDir), psSingleQuote(taskName))
	if _, err := runHiddenPowerShell(ctx, script); err != nil {
		return queryAutoStartStatus(ctx, taskName), err
	}
	return queryAutoStartStatus(ctx, taskName), nil
}
