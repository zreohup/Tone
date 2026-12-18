//go:build !linux

package main

import "os"

func hardenProcessDumpable() error {
	if os.Getpid() <= 0 {
		return os.ErrInvalid
	}
	return nil
}
