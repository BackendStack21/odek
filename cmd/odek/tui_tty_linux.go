package main

import (
	"bytes"
	"fmt"
	"os"
	"syscall"
)

// keeperForwardsAll tells whether a process that has given up the terminal no
// longer gets its signals.
const keeperForwardsAll = false

// reopenTerminal has nothing to do: /dev/tty was the terminal itself when it
// was opened, and stays it.
func reopenTerminal() error { return nil }

// inForeground tells whether the shell that has started odek lets it have the
// terminal, and whether that is known at all. Only a process that still has
// the terminal can tell, and the parent does.
func inForeground() (front, known bool) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", os.Getppid()))
	if err != nil {
		return false, false
	}
	// The name of the program may contain anything.
	var state string
	var ppid, group, session, tty, foreground int
	if _, err := fmt.Sscan(string(data[bytes.LastIndexByte(data, ')')+1:]), &state, &ppid, &group, &session, &tty, &foreground); err != nil || tty == 0 || foreground <= 0 {
		return false, false
	}
	return foreground == syscall.Getpgrp(), true
}
