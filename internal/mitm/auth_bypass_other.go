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
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	switch runtime.GOOS {
	case "darwin":
		b64 := base64.StdEncoding.EncodeToString(raw)
		_ = exec.Command("security", "delete-generic-password", "-s", "gemini", "-a", KeyringUser).Run()
		return exec.Command("security", "add-generic-password", "-s", "gemini", "-a", KeyringUser, "-w", "go-keyring-base64:"+b64, "-A").Run()
	case "linux":
		cmd := exec.Command("secret-tool", "store", "--label=Antigravity", "service", "gemini", "username", KeyringUser)
		cmd.Stdin = bytes.NewReader(raw)
		return cmd.Run()
	default:
		return errors.New("mitm: keyring unsupported on this OS")
	}
}

func readSystemKeyringPlatform() (*oauthTokenPayload, error) {
	var raw []byte
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.Command("security", "find-generic-password", "-s", "gemini", "-a", KeyringUser, "-w").Output()
		if err != nil {
			return nil, err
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
	case "linux":
		out, err := exec.Command("secret-tool", "lookup", "service", "gemini", "username", KeyringUser).Output()
		if err != nil {
			return nil, err
		}
		raw = out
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
		return exec.Command("security", "delete-generic-password", "-s", "gemini", "-a", KeyringUser).Run()
	case "linux":
		return exec.Command("secret-tool", "clear", "service", "gemini", "username", KeyringUser).Run()
	default:
		return nil
	}
}
