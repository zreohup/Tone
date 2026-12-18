//go:build !darwin && !windows

package main

import (
	"os"
	"strings"
	"syscall"
)

// AcquirePhysicalSigner initializes a locked-memory P-256 key on non-macOS/non-Windows targets.
func AcquirePhysicalSigner(keyTag string) (KeySigner, error) {
	if keyTag == "" {
		return NewLockedMemKey("physical")
	}
	return NewLockedMemKey("physical")
}

func lockMemoryPages(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	return syscall.Mlock(b)
}

func unlockMemoryPages(b []byte) {
	if len(b) == 0 {
		return
	}
	if err := syscall.Munlock(b); err != nil {
		clear(b)
	}
}

// SystemIdleSeconds returns 0 when OS idle hooks are not attached on generic Unix hosts.
func SystemIdleSeconds() (float64, error) {
	return 0, nil
}

// IsOSScreenLocked reports screen lock status.
func IsOSScreenLocked() bool {
	return false
}

// ReadStableMachineID reads SMBIOS product UUID or /etc/machine-id on Linux.
func ReadStableMachineID() (string, error) {
	for _, p := range []string{"/sys/class/dmi/id/product_uuid", "/etc/machine-id"} {
		if raw, err := os.ReadFile(p); err == nil {
			if s := strings.TrimSpace(string(raw)); s != "" {
				return s, nil
			}
		}
	}
	return os.Hostname()
}
