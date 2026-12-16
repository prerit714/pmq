package main

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// command is a shell command that is killed, together with everything it
// spawned, when its context ends.
//
// The process is put in a Job Object, so that children it detached (for
// example with Start-Process) are killed too, and so that everything dies if
// the daemon itself is killed. taskkill is the fallback when no Job Object
// could be set up.
type command struct {
	*exec.Cmd
	mu     sync.Mutex
	job    windows.Handle
	killed bool
}

func newCommand(ctx context.Context, shell, cmdline string) (*command, error) {
	argv, err := shellArgv(shell, cmdline)
	if err != nil {
		return nil, err
	}
	c := &command{Cmd: exec.CommandContext(ctx, argv[0], argv[1:]...)}
	// Own process group: the console's Ctrl-C reaches only the daemon.
	c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
	if shell == shellCmd {
		// cmd does not parse its command line the way Go quotes it. With /s
		// it strips the outer quotes and takes the rest literally.
		c.SysProcAttr.CmdLine = `cmd /d /s /c "` + cmdline + `"`
	}
	c.Cancel = c.kill
	return c, nil
}

func (c *command) start() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.Start(); err != nil {
		return err
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil // run without one
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return nil
	}
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(c.Process.Pid))
	if err != nil {
		windows.CloseHandle(job)
		return nil
	}
	defer windows.CloseHandle(proc)
	if err := windows.AssignProcessToJobObject(job, proc); err != nil {
		windows.CloseHandle(job)
		return nil
	}
	c.job = job
	return nil
}

func (c *command) kill() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.killed = true
	if c.job != 0 {
		return windows.TerminateJobObject(c.job, 1)
	}
	return exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(c.Process.Pid)).Run()
}

// release is called after Wait. If the command ended by itself, processes it
// left in the background keep running, as they do after any shell command;
// if it was killed, they go with it.
func (c *command) release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.job == 0 {
		return
	}
	if !c.killed {
		info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
		windows.SetInformationJobObject(c.job, windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	}
	windows.CloseHandle(c.job)
	c.job = 0
}

// lockFile takes an exclusive lock on f without waiting. The lock is released
// when f is closed or the process dies.
func lockFile(f *os.File) error {
	var ol windows.Overlapped
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol)
}

// enableANSI turns on ANSI colour codes for the console f and reports whether
// that worked. Windows Terminal has them on already; the old console needs it.
func enableANSI(f *os.File) bool {
	h := windows.Handle(f.Fd())
	var mode uint32
	if windows.GetConsoleMode(h, &mode) != nil {
		return false
	}
	return windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil
}
