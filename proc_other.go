//go:build !unix

package argus

import "syscall"

func monitorAttrs() *syscall.SysProcAttr { return nil }

// processAlive: assumed alive where it can't be checked (its crash file is then left alone).
func processAlive(pid int) bool { return true }
