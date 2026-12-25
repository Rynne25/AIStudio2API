//go:build !windows

package mitm

func flushDNSWindows() error {
	return nil
}
