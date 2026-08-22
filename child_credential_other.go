//go:build !linux

package main

import "syscall"

// The image is Linux-only. This exists so the package still builds and tests on
// a developer machine, where dropping privileges is neither possible nor needed.
func childCredential(_, _ uint32) *syscall.SysProcAttr {
	return nil
}
