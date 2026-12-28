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
	legacyRaw, unifiedRaw, err := prepareKeyringPayloads(payload)
	if err != nil {
		return err
	}

	switch runtime.GOOS {
	case "darwin":
		var errs []error
		for _, item := range []struct {
			user string
			raw  []byte
		}{
			{KeyringUser, legacyRaw},
			{KeyringUnifiedUser, unifiedRaw},
		} {
			b64 := base64.StdEncoding.EncodeToString(item.raw)
			// -U updates in place without deleting an existing credential on failure.
			if out, err := exec.Command("security", "add-generic-password", "-U", "-s", "gemini", "-a", item.user, "-w", "go-keyring-base64:"+b64).CombinedOutput(); err != nil {
				errs = append(errs, errors.New("darwin keyring write "+item.user+" failed: "+strings.TrimSpace(string(out))))
			}
		}
		return errors.Join(errs...)
	case "linux":
		var errs []error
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
				errs = append(errs, errors.New("linux secret-tool write "+item.user+" failed: "+err.Error()))
			}
		}
		return errors.Join(errs...)
	default:
		return errors.New("mitm: keyring unsupported on this OS")
	}
}

func readSystemKeyringSlot(user string) (*oauthTokenPayload, error) {
	var raw []byte
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.Command("security", "find-generic-password", "-s", "gemini", "-a", user, "-w").Output()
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
		out, err := exec.Command("secret-tool", "lookup", "service", "gemini", "username", user).Output()
		if err != nil {
			return nil, err
		}
		raw = out
	default:
		return nil, errors.New("mitm: keyring unsupported on this OS")
	}
	if len(raw) == 0 {
		return nil, errors.New("mitm: keyring entry not found")
	}
	var payload oauthTokenPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	return &payload, nil
}

func readSystemKeyringPlatform() (*oauthTokenPayload, error) {
	for _, user := range []string{KeyringUnifiedUser, KeyringUser} {
		payload, err := readSystemKeyringSlot(user)
		if err == nil && payload != nil {
			return payload, nil
		}
	}
	return nil, errors.New("mitm: keyring entry not found")
}

func deleteSystemKeyringPlatform(mockOnly bool) error {
	var errs []error
	for _, user := range []string{KeyringUnifiedUser, KeyringUser} {
		if mockOnly {
			payload, err := readSystemKeyringSlot(user)
			if err != nil || payload == nil || !isMockBypassAccessToken(payload.Token.AccessToken) {
				continue
			}
		}
		switch runtime.GOOS {
		case "darwin":
			if err := exec.Command("security", "delete-generic-password", "-s", "gemini", "-a", user).Run(); err != nil {
				errs = append(errs, err)
			}
		case "linux":
			if err := exec.Command("secret-tool", "clear", "service", "gemini", "username", user).Run(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
