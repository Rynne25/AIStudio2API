//go:build !windows

package mitm

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os/exec"
	"runtime"
	"strings"
)

func writeSystemKeyringPlatform(payload oauthTokenPayload) error {
	legacyPayload := payload
	legacyPayload.Unified = false
	legacyPayload.WriterID = ""
	legacyRaw, err := json.Marshal(legacyPayload)
	if err != nil {
		return err
	}

	unifiedPayload := payload
	unifiedPayload.Unified = true
	if strings.TrimSpace(unifiedPayload.WriterID) == "" {
		unifiedPayload.WriterID = newRandomUUID()
	}
	unifiedRaw, err := json.Marshal(unifiedPayload)
	if err != nil {
		return err
	}

	switch runtime.GOOS {
	case "darwin":
		for _, item := range []struct {
			user string
			raw  []byte
		}{
			{KeyringUser, legacyRaw},
			{KeyringUnifiedUser, unifiedRaw},
		} {
			b64 := base64.StdEncoding.EncodeToString(item.raw)
			_ = exec.Command("security", "delete-generic-password", "-s", "gemini", "-a", item.user).Run()
			if err := exec.Command("security", "add-generic-password", "-s", "gemini", "-a", item.user, "-w", "go-keyring-base64:"+b64, "-A").Run(); err != nil {
				return err
			}
		}
		return nil
	case "linux":
		for _, item := range []struct {
			user string
			raw  []byte
		}{
			{KeyringUser, legacyRaw},
			{KeyringUnifiedUser, unifiedRaw},
		} {
			cmd := exec.Command("secret-tool", "store", "--label=Antigravity", "service", "gemini", "username", item.user)
			cmd.Stdin = bytes.NewReader(item.raw)
			if err := cmd.Run(); err != nil {
				return err
			}
		}
		return nil
	default:
		return errors.New("mitm: keyring unsupported on this OS")
	}
}

func readSystemKeyringPlatform() (*oauthTokenPayload, error) {
	var raw []byte
	switch runtime.GOOS {
	case "darwin":
		for _, user := range []string{KeyringUnifiedUser, KeyringUser} {
			out, err := exec.Command("security", "find-generic-password", "-s", "gemini", "-a", user, "-w").Output()
			if err != nil {
				continue
			}
			s := strings.TrimSpace(string(out))
			if strings.HasPrefix(s, "go-keyring-base64:") {
				dec, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(s, "go-keyring-base64:"))
				if err != nil {
					return nil, err
				}
				raw = dec
			} else {
				raw = []byte(s)
			}
			break
		}
		if len(raw) == 0 {
			return nil, errors.New("mitm: keyring entry not found")
		}
	case "linux":
		for _, user := range []string{KeyringUnifiedUser, KeyringUser} {
			out, err := exec.Command("secret-tool", "lookup", "service", "gemini", "username", user).Output()
			if err != nil {
				continue
			}
			raw = out
			break
		}
		if len(raw) == 0 {
			return nil, errors.New("mitm: keyring entry not found")
		}
	default:
		return nil, errors.New("mitm: keyring unsupported on this OS")
	}
	var payload oauthTokenPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	return &payload, nil
}

func deleteSystemKeyringPlatform() error {
	switch runtime.GOOS {
	case "darwin":
		_ = exec.Command("security", "delete-generic-password", "-s", "gemini", "-a", KeyringUnifiedUser).Run()
		return exec.Command("security", "delete-generic-password", "-s", "gemini", "-a", KeyringUser).Run()
	case "linux":
		_ = exec.Command("secret-tool", "clear", "service", "gemini", "username", KeyringUnifiedUser).Run()
		return exec.Command("secret-tool", "clear", "service", "gemini", "username", KeyringUser).Run()
	default:
		return nil
	}
}
