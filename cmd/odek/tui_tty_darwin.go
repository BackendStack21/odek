package main

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// inForeground tells whether the shell that has started odek lets it have the
// terminal, and whether that is known at all. Only a process that still has
// the terminal can tell, and the parent does.
func inForeground() (front, known bool) {
	p, err := unix.SysctlKinfoProc("kern.proc.pid", os.Getppid())
	if err != nil || p.Eproc.Tpgid <= 0 {
		return false, false
	}
	return int(p.Eproc.Tpgid) == syscall.Getpgrp(), true
}
