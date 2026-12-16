//go:build unix

package main

import (
	"context"
	"os"
	"os/exec"
	"syscall"
)

// command is a shell command that is killed, together with everything it
// spawned, when its context ends.
type command struct {
	*exec.Cmd
}

func newCommand(ctx context.Context, shell, cmdline string) (*command, error) {
	argv, err := shellArgv(shell, cmdline)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	// Own process group: the terminal's Ctrl-C reaches only the daemon, and
	// the daemon can kill the whole group.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	return &command{Cmd: cmd}, nil
}

func (c *command) start() error { return c.Start() }

// release is called after Wait. Processes the command left in the background
// keep running, as they do after any shell command.
func (c *command) release() {}

// enableANSI reports whether f understands ANSI colour codes.
func enableANSI(f *os.File) bool { return os.Getenv("TERM") != "dumb" }
