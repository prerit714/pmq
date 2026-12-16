package main

import (
	"os/exec"
	"strings"
	"testing"
	"time"
)

// newPSBus returns a bus whose commands run in Windows PowerShell, the
// default shell on Windows.
func newPSBus(t *testing.T) *bus {
	b := newBus(t)
	b.cfg.Shell = shellPowerShell
	b.cfg.Timeout = 60 * time.Second
	return b
}

func imageRunning(image string) bool {
	out, _ := exec.Command("tasklist", "/FI", "IMAGENAME eq "+image, "/FO", "CSV", "/NH").Output()
	return strings.Contains(strings.ToLower(string(out)), strings.ToLower(image))
}

func TestPowerShellOutputIsClean(t *testing.T) {
	b := newPSBus(t)
	b.start()
	b.request("a", "echo hello")
	r := b.wait("a", "")
	if r.Status != statusDone || r.Output != "hello\r\n" {
		t.Fatalf("unexpected result: %+v", r)
	}
}

func TestPowerShellExitCodes(t *testing.T) {
	b := newPSBus(t)
	b.start()
	for _, c := range []struct {
		id, cmd, status string
		exit            int
	}{
		{"native", "cmd /c exit 3", statusFailed, 3},
		{"explicit", "exit 3", statusFailed, 3},
		{"explicit-wins", "cmd /c exit 3; exit 7", statusFailed, 7},
		{"earlier-native", "cmd /c exit 3; echo done", statusDone, 0},
		{"native-ok", "cmd /c exit 0", statusDone, 0},
		{"throw", "throw 'bad'", statusFailed, 1},
	} {
		b.request(c.id, c.cmd)
		if r := b.wait(c.id, ""); r.Status != c.status || r.Exit != c.exit {
			t.Errorf("%s: %q gave status=%s exit=%d, want %s %d\n%s", c.id, c.cmd, r.Status, r.Exit, c.status, c.exit, r.Output)
		}
	}
}

func TestPowerShellUnicodeRoundTrips(t *testing.T) {
	const want = "héllo ₹ 日本語 ✓"
	b := newPSBus(t)
	b.start()
	b.request("ps", "Write-Output '"+want+"'")
	if r := b.wait("ps", ""); r.Output != want+"\r\n" {
		t.Errorf("PowerShell output: %q", r.Output)
	}
	b.request("native", `cmd /c "echo `+want+`"`)
	if r := b.wait("native", ""); r.Output != want+"\r\n" {
		t.Errorf("native output: %q", r.Output)
	}
}

func TestPowerShellErrorsAreText(t *testing.T) {
	b := newPSBus(t)
	b.start()
	b.request("unknown", "definitely-not-a-command")
	r := b.wait("unknown", "")
	if r.Status != statusFailed || !strings.Contains(r.Output, "is not recognized") {
		t.Errorf("unknown command: %+v", r)
	}
	b.request("mixed", `cmd /c "echo out & echo err 1>&2"`)
	if r := b.wait("mixed", ""); r.Output != "out \r\nerr \r\n" {
		t.Errorf("mixed: %q", r.Output)
	}
	// A non-terminating error does not fail the command (README, Protocol).
	b.request("nonterm", "Write-Error 'boom'; 'after'")
	r = b.wait("nonterm", "")
	if r.Status != statusDone || !strings.Contains(r.Output, "boom") || !strings.HasSuffix(r.Output, "after\r\n") {
		t.Errorf("non-terminating error: %+v", r)
	}
	for _, r := range b.outbox() {
		if strings.Contains(r.Output, "CLIXML") || strings.Contains(r.Output, "<Objs") {
			t.Errorf("%s: CLIXML in output: %q", r.ID, r.Output)
		}
	}
}

func TestPowerShellTimeoutKillsTree(t *testing.T) {
	if imageRunning("PING.EXE") {
		t.Skip("another ping.exe is running; cannot tell them apart")
	}
	b := newPSBus(t)
	b.cfg.Timeout = 3 * time.Second
	b.start()
	b.request("a", `cmd /c "ping -n 900 127.0.0.1 >NUL"`)
	r := b.wait("a", "")
	if r.Status != statusTimeout || r.Exit != -1 {
		t.Fatalf("unexpected result: %+v", r)
	}
	deadline := time.Now().Add(3 * time.Second)
	for imageRunning("PING.EXE") {
		if time.Now().After(deadline) {
			exec.Command("taskkill", "/F", "/IM", "PING.EXE").Run()
			t.Fatal("ping.exe survived the timeout")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestPowerShellCancelAndRecovery(t *testing.T) {
	b := newPSBus(t)
	stop := b.start()
	b.request("a", "'begun'; Start-Sleep 60")
	b.request("b", "echo b")
	b.wait("a", statusStarted)
	time.Sleep(time.Second) // let PowerShell start
	begin := time.Now()
	stop()
	if took := time.Since(begin); took > 5*time.Second {
		t.Fatalf("shutdown took %v", took)
	}
	if r := b.wait("a", ""); r.Status != statusInterrupted || r.Exit != -1 {
		t.Fatalf("unexpected result: %+v", r)
	}
	b.start()
	if r := b.wait("b", ""); r.Status != statusDone {
		t.Fatalf("unexpected result: %+v", r)
	}
	if n := len(b.lines("a")); n != 2 {
		t.Fatalf("want 2 lines for a, got %d", n)
	}
}

func TestCmdShell(t *testing.T) {
	b := newPSBus(t)
	b.cfg.Shell = shellCmd
	b.start()
	b.request("a", `echo "a b" & exit /b 4`)
	if r := b.wait("a", ""); r.Status != statusFailed || r.Exit != 4 || r.Output != "\"a b\" \r\n" {
		t.Fatalf("unexpected result: %+v", r)
	}
}

func waitImageGone(t *testing.T, image string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for imageRunning(image) {
		if time.Now().After(deadline) {
			exec.Command("taskkill", "/F", "/IM", image).Run()
			t.Fatalf("%s survived", image)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A child detached with Start-Process is outside the process tree, so only
// the Job Object can reach it.
func TestDetachedChildDiesWhenCommandIsKilled(t *testing.T) {
	if imageRunning("PING.EXE") {
		t.Skip("another ping.exe is running; cannot tell them apart")
	}
	b := newPSBus(t)
	b.start()
	b.send(Request{ID: "a", Timeout: "4s", Cmd: "Start-Process ping -ArgumentList '-n 900 127.0.0.1' -WindowStyle Hidden; 'begun'; Start-Sleep 60"})
	if r := b.wait("a", ""); r.Status != statusTimeout {
		t.Fatalf("unexpected result: %+v", r)
	}
	waitImageGone(t, "PING.EXE")
}

func TestDetachedChildSurvivesNormalEnd(t *testing.T) {
	if imageRunning("PING.EXE") {
		t.Skip("another ping.exe is running; cannot tell them apart")
	}
	b := newPSBus(t)
	b.start()
	b.request("a", "Start-Process ping -ArgumentList '-n 900 127.0.0.1' -WindowStyle Hidden; 'begun'")
	if r := b.wait("a", ""); r.Status != statusDone {
		t.Fatalf("unexpected result: %+v", r)
	}
	time.Sleep(500 * time.Millisecond)
	alive := imageRunning("PING.EXE")
	exec.Command("taskkill", "/F", "/IM", "PING.EXE").Run()
	if !alive {
		t.Fatal("a detached child was killed although the command ended normally")
	}
}
