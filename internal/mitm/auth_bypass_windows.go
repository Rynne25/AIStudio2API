//go:build windows

package mitm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
	"unicode/utf16"
)

const keyringCmdTimeout = 5 * time.Second

func encodePowerShellUTF16Base64(script string) string {
	full := "$ProgressPreference = 'SilentlyContinue'\n" + script
	runes := utf16.Encode([]rune(full))
	raw := make([]byte, len(runes)*2)
	for i, r := range runes {
		raw[i*2] = byte(r)
		raw[i*2+1] = byte(r >> 8)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func runHiddenPowerShell(script string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), keyringCmdTimeout)
	defer cancel()

	encoded := encodePowerShellUTF16Base64(script)
	cmd := exec.CommandContext(ctx, "powershell",
		"-NoProfile", "-NonInteractive", "-OutputFormat", "Text",
		"-ExecutionPolicy", "Bypass", "-EncodedCommand", encoded,
	)
	hideCmdWindow(cmd)
	out, err := cmd.CombinedOutput()
	trimmed := strings.TrimSpace(string(out))
	if err != nil {
		// Never expose raw token payloads in error messages.
		return "", fmt.Errorf("mitm: windows credential manager command failed: %w", err)
	}
	return trimmed, nil
}

const winCredCSharpType = `
using System;
using System.Runtime.InteropServices;
using System.Text;
public class AgyWinCred {
  [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
  public struct FILETIME { public uint dwLowDateTime; public uint dwHighDateTime; }
  [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
  public struct CREDENTIAL {
    public uint Flags; public uint Type; public string TargetName; public string Comment;
    public FILETIME LastWritten; public uint CredentialBlobSize; public IntPtr CredentialBlob;
    public uint Persist; public uint AttributeCount; public IntPtr Attributes; public string TargetAlias; public string UserName;
  }
  [DllImport("advapi32.dll", EntryPoint = "CredWriteW", CharSet = CharSet.Unicode, SetLastError = true)]
  public static extern bool CredWrite([In] ref CREDENTIAL cred, uint flags);
  [DllImport("advapi32.dll", EntryPoint = "CredReadW", CharSet = CharSet.Unicode, SetLastError = true)]
  public static extern bool CredRead(string target, uint type, uint reserved, out IntPtr credPtr);
  [DllImport("advapi32.dll", EntryPoint = "CredDeleteW", CharSet = CharSet.Unicode, SetLastError = true)]
  public static extern bool CredDelete(string target, uint type, uint flags);
  [DllImport("advapi32.dll", EntryPoint = "CredFree", SetLastError = true)]
  public static extern void CredFree(IntPtr credPtr);
  public static int LastErr = 0;
  public static bool Write(string target, string user, string b64Secret) {
    byte[] data = Encoding.UTF8.GetBytes(Encoding.UTF8.GetString(Convert.FromBase64String(b64Secret)));
    IntPtr ptr = Marshal.AllocHGlobal(data.Length);
    try {
      Marshal.Copy(data, 0, ptr, data.Length);
      CREDENTIAL c = new CREDENTIAL();
      c.Type = 1; c.TargetName = target; c.UserName = user;
      c.CredentialBlob = ptr; c.CredentialBlobSize = (uint)data.Length; c.Persist = 2;
      if (CredWrite(ref c, 0)) { LastErr = 0; return true; }
      LastErr = Marshal.GetLastWin32Error();
      return false;
    } finally { Marshal.FreeHGlobal(ptr); }
  }
  public static string ReadB64(string target) {
    IntPtr ptr;
    if (!CredRead(target, 1, 0, out ptr)) return "";
    try {
      CREDENTIAL c = (CREDENTIAL)Marshal.PtrToStructure(ptr, typeof(CREDENTIAL));
      byte[] data = new byte[c.CredentialBlobSize];
      Marshal.Copy(c.CredentialBlob, data, 0, (int)c.CredentialBlobSize);
      return Convert.ToBase64String(data);
    } finally { CredFree(ptr); }
  }
  public static bool Delete(string target) {
    return CredDelete(target, 1, 0);
  }
}
`

func writeSystemKeyringPlatform(payload oauthTokenPayload) error {
	legacyRaw, unifiedRaw, err := prepareKeyringPayloads(payload)
	if err != nil {
		return err
	}

	legacyB64 := base64.StdEncoding.EncodeToString(legacyRaw)
	unifiedB64 := base64.StdEncoding.EncodeToString(unifiedRaw)
	script := fmt.Sprintf(`$code = @'
%s
'@
Add-Type -TypeDefinition $code -Language CSharp
$okLegacy = [AgyWinCred]::Write('%s', '%s', '%s')
$errLegacy = if ($okLegacy) { 0 } else { [AgyWinCred]::LastErr }
$okUnified = [AgyWinCred]::Write('%s', '%s', '%s')
$errUnified = if ($okUnified) { 0 } else { [AgyWinCred]::LastErr }
if ($okLegacy -and $okUnified) { Write-Output 'OK' } else { throw "CredWrite:legacy=$errLegacy,unified=$errUnified" }`,
		winCredCSharpType,
		KeyringTarget, KeyringUser, legacyB64,
		KeyringUnifiedTarget, KeyringUnifiedUser, unifiedB64,
	)
	out, err := runHiddenPowerShell(script)
	if err != nil {
		return err
	}
	if !strings.Contains(out, "OK") {
		return errors.New("mitm: CredWrite did not confirm OK")
	}
	return nil
}

func readSystemKeyringPlatform() (*oauthTokenPayload, error) {
	script := fmt.Sprintf(`$code = @'
%s
'@
Add-Type -TypeDefinition $code -Language CSharp
$b = [AgyWinCred]::ReadB64('%s')
if ([string]::IsNullOrEmpty($b)) { $b = [AgyWinCred]::ReadB64('%s') }
if ([string]::IsNullOrEmpty($b)) { $b = [AgyWinCred]::ReadB64('%s') }
Write-Output $b`,
		winCredCSharpType, KeyringUnifiedTarget, KeyringTarget, KeyringAltTarget)
	out, err := runHiddenPowerShell(script)
	if err != nil || out == "" {
		return nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(out))
	if err != nil {
		return nil, err
	}
	var payload oauthTokenPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	return &payload, nil
}

func deleteSystemKeyringPlatform(mockOnly bool) error {
	if !mockOnly {
		script := fmt.Sprintf(`$code = @'
%s
'@
Add-Type -TypeDefinition $code -Language CSharp
[void][AgyWinCred]::Delete('%s')
[void][AgyWinCred]::Delete('%s')
[void][AgyWinCred]::Delete('%s')
Write-Output 'OK'`,
			winCredCSharpType, KeyringUnifiedTarget, KeyringTarget, KeyringAltTarget)
		_, err := runHiddenPowerShell(script)
		return err
	}

	// Read each slot independently so real credentials in another slot are never wiped.
	script := fmt.Sprintf(`$code = @'
%s
'@
Add-Type -TypeDefinition $code -Language CSharp
$targets = @('%s', '%s', '%s')
foreach ($t in $targets) {
  $b = [AgyWinCred]::ReadB64($t)
  if ([string]::IsNullOrEmpty($b)) { continue }
  try {
    $json = [System.Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($b))
    $obj = $json | ConvertFrom-Json
    $tok = [string]$obj.token.access_token
    if ($tok.StartsWith('%s')) {
      [void][AgyWinCred]::Delete($t)
    }
  } catch { }
}
Write-Output 'OK'`,
		winCredCSharpType,
		KeyringUnifiedTarget, KeyringTarget, KeyringAltTarget,
		MockBypassTokenPrefix,
	)
	_, err := runHiddenPowerShell(script)
	return err
}
