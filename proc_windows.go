package main

import (
	"context"
	"os/exec"
	"strconv"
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
	// Own process group: the console's Ctrl-C reaches only the daemon.
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
	if shell == shellCmd {
		// cmd does not parse its command line the way Go quotes it. With /s
		// it strips the outer quotes and takes the rest literally.
		cmd.SysProcAttr.CmdLine = `cmd /d /s /c "` + cmdline + `"`
	}
	cmd.Cancel = func() error {
		return exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
	}
	return cmd, nil
}
