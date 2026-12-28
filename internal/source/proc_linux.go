package source

import "syscall"

// childAttr puts restic in its own session, so that it cannot stop to ask something on
// the terminal, where nobody would see the question, and has the kernel kill it when the
// OS thread that started it goes away, which covers undisaster being killed.
func childAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL}
}
