package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// cli runs a client command against the bus and returns what it printed.
func (b *bus) cli(f func(args []string, stdout, stderr *bytes.Buffer) int, args ...string) (code int, stdout, stderr string) {
	var o, e bytes.Buffer
	code = f(append([]string{"-dir", b.dir}, args...), &o, &e)
	return code, o.String(), e.String()
}

func run(args []string, o, e *bytes.Buffer) int    { return cmdRun("run", args, o, e) }
func start(args []string, o, e *bytes.Buffer) int  { return cmdRun("start", args, o, e) }
func wait(args []string, o, e *bytes.Buffer) int   { return cmdWait(args, o, e) }
func cancel(args []string, o, e *bytes.Buffer) int { return cmdCancel(args, o, e) }
func clean(args []string, o, e *bytes.Buffer) int  { return cmdClean(args, o, e) }
func ps(args []string, o, e *bytes.Buffer) int     { return cmdPs(args, o, e) }
func logs(args []string, o, e *bytes.Buffer) int   { return cmdLogs(args, o, e) }
func status(args []string, o, e *bytes.Buffer) int { return cmdStatus(args, o, e) }

func TestRunPassesOutputAndExitCode(t *testing.T) {
	b := newBus(t)
	b.start()
	b.settle()
	if code, out, errs := b.cli(run, "echo hello"); code != 0 || out != "hello\n" || errs != "" {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	code, out, errs := b.cli(run, "-id", "three", "echo bye; exit 3")
	if code != 3 || out != "bye\n" || !strings.Contains(errs, "three failed (exit 3)") {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	if code, _, _ := b.cli(run, "-timeout", "200ms", "sleep 30"); code != exitTimeout {
		t.Fatalf("timeout: code=%d", code)
	}
	if code, _, errs := b.cli(run, "-shell", "fish", "true"); code != exitPmq || !strings.Contains(errs, "failed") {
		t.Fatalf("bad option: code=%d err=%q", code, errs)
	}
	if code, out, _ := b.cli(run, "-stdin", "in\n", "-cwd", b.dir, "cat; test -f inbox.jsonl"); code != 0 || out != "in\n" {
		t.Fatalf("stdin and cwd: code=%d out=%q", code, out)
	}
	// Several words are joined, as with ssh.
	if code, out, _ := b.cli(run, "echo", "a", "b"); code != 0 || out != "a b\n" {
		t.Fatalf("joined words: code=%d out=%q", code, out)
	}
}

func TestRunOutputModes(t *testing.T) {
	b := newBus(t)
	b.start()
	b.settle()
	cmd := "head -c 5000 /dev/zero | tr '\\0' x"
	if _, out, _ := b.cli(run, "-max-output", "400", cmd); len(out) > 400 || !strings.Contains(out, "bytes dropped") {
		t.Fatalf("bounded: %d bytes", len(out))
	}
	if _, out, _ := b.cli(run, "-max-output", "400", "-full", cmd); len(out) != 5000 {
		t.Fatalf("-full: %d bytes", len(out))
	}
	if _, out, _ := b.cli(run, "-max-output", "400", "-f", cmd); len(out) != 5000 {
		t.Fatalf("-f: %d bytes", len(out))
	}
}

func TestClientNeedsADaemon(t *testing.T) {
	b := newBus(t)
	if code, _, errs := b.cli(run, "echo hi"); code != exitPmq || !strings.Contains(errs, "not running") {
		t.Fatalf("no daemon: code=%d err=%q", code, errs)
	}
	if b.read(inboxName) != "" {
		t.Fatal("a request was queued although no daemon is running")
	}
	stop := b.start()
	b.settle()
	stop()
	if code, _, errs := b.cli(cancel, "x"); code != exitPmq || !strings.Contains(errs, "not running") {
		t.Fatalf("stopped daemon: code=%d err=%q", code, errs)
	}
	if code, _, _ := b.cli(status); code != 1 {
		t.Fatalf("status of a stopped daemon: code=%d", code)
	}
}

func TestStartWaitLogsCancelPs(t *testing.T) {
	b := newBus(t)
	b.start()
	b.settle()
	code, out, _ := b.cli(start, "-id", "srv", "echo up; sleep 60")
	if code != 0 || out != "srv\n" {
		t.Fatalf("start: code=%d out=%q", code, out)
	}
	b.wait("srv", statusStarted)
	for b.read("jobs/srv.log") == "" {
		time.Sleep(5 * time.Millisecond)
	}
	if code, out, _ := b.cli(logs, "srv"); code != 0 || out != "up\n" {
		t.Fatalf("logs: code=%d out=%q", code, out)
	}
	b.cli(run, "-id", "quick", "echo q")
	if _, out, _ := b.cli(ps); !strings.Contains(out, "srv") || !strings.Contains(out, "started") ||
		!strings.Contains(out, "[bg] echo up; sleep 60") || !strings.Contains(out, "quick") || !strings.Contains(out, "done") {
		t.Fatalf("ps:\n%s", out)
	}
	if code, out, _ := b.cli(status); code != 0 || !strings.Contains(out, "running  1 [srv]") {
		t.Fatalf("status: code=%d\n%s", code, out)
	}
	if code, out, _ := b.cli(cancel, "srv"); code != 0 || !strings.Contains(out, "cancelling") {
		t.Fatalf("cancel: code=%d out=%q", code, out)
	}
	if code, out, errs := b.cli(wait, "srv"); code != exitStopped || out != "up\n" || !strings.Contains(errs, "cancelled") {
		t.Fatalf("wait: code=%d out=%q err=%q", code, out, errs)
	}
	if code, out, _ := b.cli(cancel, "srv"); code != 1 || !strings.Contains(out, "already ended") {
		t.Fatalf("second cancel: code=%d out=%q", code, out)
	}
	if code, out, _ := b.cli(logs, "-f", "srv"); code != 0 || out != "up\n" {
		t.Fatalf("logs -f of a finished job: code=%d out=%q", code, out)
	}
}

func TestCleanCommand(t *testing.T) {
	b := newBus(t)
	stop := b.start()
	b.settle()
	b.cli(run, "-id", "a", "echo a")
	if code, out, _ := b.cli(clean); code != 0 || !strings.Contains(out, "cleaned; epoch 1; old files are in archive/") {
		t.Fatalf("clean with a daemon: code=%d out=%q", code, out)
	}
	if code, out, _ := b.cli(run, "-id", "a", "echo again"); code != 0 || out != "again\n" {
		t.Fatalf("id reuse after clean: code=%d out=%q", code, out)
	}
	stop()

	// Without a daemon the client does the clean itself.
	if code, out, _ := b.cli(clean, "-purge"); code != 0 || out != "cleaned; epoch 2\n" {
		t.Fatalf("clean without a daemon: code=%d out=%q", code, out)
	}
	if b.read(inboxName) != "" || b.read(outboxName) != "" {
		t.Fatal("queue not empty after an offline clean")
	}
	if dirs, _ := filepath.Glob(b.path("archive/*")); len(dirs) != 1 {
		t.Fatalf("archives: %v", dirs)
	}
	b.start()
	b.settle()
	if code, out, _ := b.cli(run, "-id", "a", "echo third"); code != 0 || out != "third\n" {
		t.Fatalf("after offline clean: code=%d out=%q", code, out)
	}
	if s := b.status(); s.Epoch != 2 {
		t.Fatalf("epoch = %d", s.Epoch)
	}
}

// --- pmq.sh ---

// helper runs the pmq.sh that the daemon wrote into the bus folder.
func (b *bus) helper(args ...string) (code int, stdout, stderr string) {
	b.t.Helper()
	cmd := exec.Command("sh", append([]string{b.path(helperName)}, args...)...)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		b.t.Fatal(err)
	}
	return code, o.String(), e.String()
}

func TestHelperScript(t *testing.T) {
	b := newBus(t)
	stop := b.start()
	b.settle()

	if code, out, errs := b.helper("run", "echo hello"); code != 0 || out != "hello\n" || errs != "" {
		t.Fatalf("run: code=%d out=%q err=%q", code, out, errs)
	}
	if code, out, _ := b.helper("run", "-i", "three", "echo bye; exit 3"); code != 3 || out != "bye\n" {
		t.Fatalf("exit code: code=%d out=%q", code, out)
	}
	// Characters that need escaping in JSON survive the trip.
	awkward := "printf '%s\\n' 'a\"b' 'c\\d' 'tab\there'\necho second line"
	if code, out, _ := b.helper("run", awkward); code != 0 || out != "a\"b\nc\\d\ntab\there\nsecond line\n" {
		t.Fatalf("awkward: code=%d out=%q", code, out)
	}
	if code, _, errs := b.helper("run", "-t", "200ms", "sleep 30"); code != 124 || !strings.Contains(errs, "time limit") {
		t.Fatalf("timeout: code=%d err=%q", code, errs)
	}
	if code, out, _ := b.helper("run", "-d", b.dir, "test -f inbox.jsonl && echo in dir"); code != 0 || out != "in dir\n" {
		t.Fatalf("cwd: code=%d out=%q", code, out)
	}
	if code, _, errs := b.helper("run", "-t", "soon", "true"); code != 126 || !strings.Contains(errs, `pmq: bad "timeout" "soon"`) {
		t.Fatalf("bad option: code=%d err=%q", code, errs)
	}
	if code, _, errs := b.helper("run", "-i", "Bad/Id", "true"); code != 126 || !strings.Contains(errs, "lower-case") {
		t.Fatalf("bad id: code=%d err=%q", code, errs)
	}

	// Long output is cut to its start and end.
	code, out, _ := b.helper("run", "-i", "big", "echo FIRST; head -c 200000 /dev/zero | tr '\\0' x; echo; echo LAST")
	if code != 0 || len(out) > 66000 || !strings.HasPrefix(out, "FIRST\n") || !strings.HasSuffix(out, "LAST\n") || !strings.Contains(out, "bytes dropped here") {
		t.Fatalf("big: code=%d len=%d", code, len(out))
	}
	if _, out, _ := b.helper("output", "big"); len(out) != 200012 {
		t.Fatalf("output: %d bytes", len(out))
	}

	// Background: start, cancel, wait.
	code, out, _ = b.helper("start", "-i", "srv", "echo up; sleep 60")
	if code != 0 || out != "srv\n" {
		t.Fatalf("start: code=%d out=%q", code, out)
	}
	b.wait("srv", statusStarted)
	if code, out, _ := b.helper("cancel", "srv"); code != 0 || !strings.Contains(out, `cancelling "srv"`) {
		t.Fatalf("cancel: code=%d out=%q", code, out)
	}
	if code, _, errs := b.helper("wait", "srv"); code != 125 || !strings.Contains(errs, "cancelled") {
		t.Fatalf("wait: code=%d err=%q", code, errs)
	}
	if code, _, _ := b.helper("cancel", "nobody"); code == 0 {
		t.Fatal("cancel of an unknown id succeeded")
	}

	if code, out, _ := b.helper("status"); code != 0 || !strings.Contains(out, `"state": "running"`) {
		t.Fatalf("status: code=%d out=%q", code, out)
	}
	if code, out, _ := b.helper("clean"); code != 0 || !strings.Contains(out, "cleaned; epoch 1") {
		t.Fatalf("clean: code=%d out=%q", code, out)
	}
	if code, out, _ := b.helper("run", "-i", "three", "echo reused"); code != 0 || out != "reused\n" {
		t.Fatalf("after clean: code=%d out=%q", code, out)
	}
	if code, out, _ := b.helper("help"); code != 0 || !strings.Contains(out, "pmq.sh run") {
		t.Fatalf("help: code=%d out=%q", code, out)
	}

	stop()
	if code, _, errs := b.helper("run", "echo hi"); code != 126 || !strings.Contains(errs, "not running") {
		t.Fatalf("no daemon: code=%d err=%q", code, errs)
	}
}

func TestHelperScriptIsInstalled(t *testing.T) {
	b := newBus(t)
	b.start()
	b.settle()
	data, err := os.ReadFile(b.path(helperName))
	if err != nil || !bytes.Equal(data, helperScript) || bytes.Contains(data, []byte("\r")) {
		t.Fatalf("pmq.sh in the folder: %v, %d bytes", err, len(data))
	}
}
