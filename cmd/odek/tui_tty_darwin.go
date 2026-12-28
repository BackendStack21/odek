package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// keeperForwardsAll tells whether a process that has given up the terminal no
// longer gets its signals: ctrl+c, and that the size has changed.
const keeperForwardsAll = true

// reopenTerminal makes what this process has opened as /dev/tty refer to the
// terminal by its own name. Here, /dev/tty stands for whatever the controlling
// terminal is at the moment, and fails once there is none.
func reopenTerminal() error {
	var alias unix.Stat_t
	if err := unix.Stat("/dev/tty", &alias); err != nil {
		return err
	}
	self, err := unix.SysctlKinfoProc("kern.proc.pid", os.Getpid())
	if err != nil {
		return err
	}
	name, err := terminalName(self.Eproc.Tdev)
	if err != nil {
		return err
	}
	for fd := range 1024 { // more than that select cannot take
		var st unix.Stat_t
		if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFCHR || st.Rdev != alias.Rdev {
			continue
		}
		if err := reopenAs(fd, name); err != nil {
			return &os.PathError{Op: "open", Path: name, Err: err}
		}
	}
	return nil
}

func terminalName(dev int32) (string, error) {
	entries, err := os.ReadDir("/dev")
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if e.Name() == "tty" || !strings.HasPrefix(e.Name(), "tty") && e.Name() != "console" {
			continue
		}
		var st unix.Stat_t
		name := filepath.Join("/dev", e.Name())
		if unix.Stat(name, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFCHR && st.Rdev == dev {
			return name, nil
		}
	}
	return "", errors.New("it has no name")
}

// reopenAs replaces what fd refers to and keeps its flags.
func reopenAs(fd int, name string) error {
	status, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil {
		return err
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	if err != nil {
		return err
	}
	opened, err := unix.Open(name, status&(unix.O_ACCMODE|unix.O_NONBLOCK)|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(opened)
	syscall.ForkLock.RLock() // no process may start before the flags are set
	defer syscall.ForkLock.RUnlock()
	if err := unix.Dup2(opened, fd); err != nil {
		return err
	}
	_, err = unix.FcntlInt(uintptr(fd), unix.F_SETFD, flags)
	return err
}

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
