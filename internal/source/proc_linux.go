package source

import "syscall"

// childAttr puts restic in its own process group and has the kernel kill it when the
// OS thread that started it goes away, which covers restoredrill being killed.
func childAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}
