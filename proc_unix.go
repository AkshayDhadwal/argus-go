//go:build unix

package argus

import "syscall"

// monitorAttrs: the crash monitor in a process group of its own, so the terminal's Ctrl-C reaches only the app.
func monitorAttrs() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }

// processAlive: a process with this PID exists (signal 0 checks without sending).
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
