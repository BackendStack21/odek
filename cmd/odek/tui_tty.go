//go:build linux || darwin

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// A process can type into its controlling terminal (TIOCSTI), as if the
// operator had pressed the keys: an approval that is asked for there is worth
// nothing if the commands that need approval share the terminal. So odek gives
// up its controlling terminal before it starts any other process. They cannot
// get it back, as only a session leader without one can acquire a terminal,
// and only one that no other session has. The interface goes on with the file
// descriptor that it has.
//
// This is not a boundary against root, who can type into any terminal, nor
// does it keep other processes of the operator from drawing in this one. What
// keeps commands from that is the sandbox.

// keeperEnv tells the child of keepTerminal the process that keeps the terminal.
const keeperEnv = "ODEK_TERMINAL_KEEPER"

// detachTerminal gives up the controlling terminal.
func detachTerminal() error {
	fd, err := unix.Open("/dev/tty", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil // there is none
	}
	unix.Close(fd)
	if err := reopenTerminal(); err != nil {
		return fmt.Errorf("cannot detach from the terminal: %w", err)
	}
	// Opened only now: on macOS just /dev/tty itself knows TIOCNOTTY, and
	// reopenTerminal has replaced whatever referred to it before.
	fd, err = unix.Open("/dev/tty", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("cannot detach from the terminal: %w", err)
	}
	defer unix.Close(fd)
	if err := unix.IoctlSetInt(fd, unix.TIOCNOTTY, 0); err != nil {
		return fmt.Errorf("cannot detach from the terminal: %w", err)
	}
	if fd, err := unix.Open("/dev/tty", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0); err == nil {
		unix.Close(fd)
		return errors.New("cannot detach from the terminal")
	}
	return nil
}

// keepTerminal runs odek as a child process if this one must keep the terminal
// for it. The leader of a session must, as with "xterm -e odek" or in a
// container: if it gives up the terminal, the whole session loses it. It
// returns the exit code of the child, and whether there was one.
func keepTerminal() (code int, moved bool, err error) {
	sid, err := unix.Getsid(0)
	if err != nil {
		return 0, false, err
	}
	keeper := os.Getenv(keeperEnv)
	_ = os.Unsetenv(keeperEnv) // it is not for the processes that odek starts
	if sid != os.Getpid() && (!keeperForwardsAll || keeper == strconv.Itoa(os.Getppid())) {
		return 0, false, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return 0, false, err
	}
	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Args[0] = os.Args[0]
	cmd.Env = append(os.Environ(), keeperEnv+"="+strconv.Itoa(os.Getpid()))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// Where the child gets the signals of the terminal itself, others are for
	// it.
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP)
	if keeperForwardsAll {
		signal.Notify(signals, syscall.SIGWINCH)
	}
	// They stay caught to the end: when the child is gone, so is this process.
	if err := cmd.Start(); err != nil {
		signal.Stop(signals)
		return 0, false, err
	}
	go func() {
		for s := range signals {
			if keeperForwardsAll || s == syscall.SIGTERM || s == syscall.SIGHUP {
				_ = cmd.Process.Signal(s)
			}
		}
	}()
	err = cmd.Wait()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal()), true, nil
		}
		return exit.ExitCode(), true, nil
	}
	return 0, true, err
}
