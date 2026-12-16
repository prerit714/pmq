//go:build unix

package main

import (
	"context"
	"os/exec"
	"syscall"
)

// newCommand returns cmdline as a command in the given shell that is killed,
// together with everything it spawned, when ctx ends.
func newCommand(ctx context.Context, shell, cmdline string) (*exec.Cmd, error) {
	argv, err := shellArgv(shell, cmdline)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	// Own process group: the terminal's Ctrl-C reaches only the daemon, and
	// the daemon can kill the whole group.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	return cmd, nil
}
