//go:build unix

package main

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func processGone(pid int) bool {
	if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
		return true
	}
	// A zombie waiting for a slow reaper is dead for our purposes.
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	i := bytes.LastIndexByte(stat, ')')
	return i >= 0 && i+2 < len(stat) && stat[i+2] == 'Z'
}

func TestTimeoutKillsProcessGroup(t *testing.T) {
	b := newBus(t)
	b.cfg.Timeout = 300 * time.Millisecond
	b.start()
	b.request("a", "sleep 30 & echo $!; wait")
	begin := time.Now()
	r := b.wait("a", "")
	if r.Status != statusTimeout || r.Exit != -1 {
		t.Fatalf("unexpected result: %+v", r)
	}
	if took := time.Since(begin); took > 5*time.Second {
		t.Fatalf("timeout took %v", took)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(r.Output))
	if err != nil {
		t.Fatalf("no pid in output %q", r.Output)
	}
	deadline := time.Now().Add(3 * time.Second)
	for !processGone(pid) {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("background child %d survived the timeout", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The daemon keeps working afterwards.
	b.request("b", "echo next")
	if r := b.wait("b", ""); r.Output != "next\n" {
		t.Fatalf("unexpected result: %+v", r)
	}
}

func TestBackgroundChildHoldingOutputDoesNotHang(t *testing.T) {
	b := newBus(t)
	b.start()
	b.request("a", "sleep 30 & echo $! started")
	begin := time.Now()
	r := b.wait("a", "")
	if r.Status != statusDone || !strings.Contains(r.Output, "started") {
		t.Fatalf("unexpected result: %+v", r)
	}
	if took := time.Since(begin); took > 8*time.Second {
		t.Fatalf("took %v", took)
	}
	if pid, err := strconv.Atoi(strings.Fields(r.Output)[0]); err == nil {
		syscall.Kill(pid, syscall.SIGKILL)
	}
}
