//go:build !linux && !darwin

package main

import "errors"

// tuiAvailable tells whether there is a terminal to show the interface in.
func tuiAvailable() bool { return false }

func leaveSessionLeader() (code int, moved bool, err error) { return 0, false, nil }

func tuiCmd([]string) error {
	return errors.New("the full-screen interface runs on Linux and macOS only: use odek repl, or odek serve")
}
