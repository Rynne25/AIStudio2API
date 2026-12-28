//go:build !windows

package app

func ensureChromeDBSCPolicyDisabledOnce(_ func(source, level, message string, attrs ...any)) {}
