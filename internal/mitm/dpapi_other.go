//go:build !windows

package mitm

import "errors"

func protectPoolBytes(plain []byte) ([]byte, error) {
	if len(plain) == 0 {
		return nil, nil
	}
	return nil, errors.New("mitm pool: OS-level token encryption unavailable on this platform")
}

func unprotectPoolBytes(cipher []byte) ([]byte, error) {
	if len(cipher) == 0 {
		return nil, nil
	}
	return nil, errors.New("mitm pool: OS-level token encryption unavailable on this platform")
}
