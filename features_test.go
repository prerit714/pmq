package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// --- output: head and tail, output file, result file ---

func TestLongOutputKeepsHeadAndTail(t *testing.T) {
	b := newBus(t)
	b.cfg.MaxOutput = 4096
	b.start()
	b.request("a", "echo FIRST LINE; head -c 3000000 /dev/zero | tr '\\0' x; echo; echo LAST LINE")
	r := b.wait("a", "")
	if r.Status != statusDone || !r.Truncated || len(r.Output) > 4096 {
		t.Fatalf("status=%s truncated=%v len=%d", r.Status, r.Truncated, len(r.Output))
	}
	for _, want := range []string{"FIRST LINE\n", "LAST LINE\n", "bytes dropped here; full output in jobs/a.log]"} {
		if !strings.Contains(r.Output, want) {
			t.Errorf("output lacks %q", want)
		}
	}
	if r.OutputBytes != 3000022 || r.OutputFile != "jobs/a.log" {
		t.Errorf("output_bytes=%d output_file=%q", r.OutputBytes, r.OutputFile)
	}
	if fi, err := os.Stat(b.path("jobs/a.log")); err != nil || fi.Size() != r.OutputBytes {
		t.Errorf("output file: %v, %v", fi, err)
	}
}

func TestOutboxLineIsBoundedByDefault(t *testing.T) {
	b := newBus(t)
	b.cfg.MaxOutput = 0 // the real default
	b.start()
	b.request("a", "head -c 5000000 /dev/zero | tr '\\0' x")
	r := b.wait("a", "")
	if !r.Truncated || len(r.Output) > 64<<10 || r.OutputBytes != 5000000 {
		t.Fatalf("truncated=%v len=%d bytes=%d", r.Truncated, len(r.Output), r.OutputBytes)
	}
	if n := len(b.read(outboxName)); n > 70<<10 {
		t.Fatalf("outbox is %d bytes", n)
	}
}

func TestOutputFileIsCapped(t *testing.T) {
	b := newBus(t)
	b.cfg.MaxLog = 1000
	b.start()
	b.request("a", "head -c 5000 /dev/zero | tr '\\0' x")
	b.wait("a", "")
	if n := len(b.read("jobs/a.log")); n != 1000 {
		t.Fatalf("output file is %d bytes", n)
	}
}

func TestOutputFileGrowsWhileRunning(t *testing.T) {
	b := newBus(t)
	b.start()
	b.request("a", "echo one; sleep 1; echo two")
	started := b.wait("a", statusStarted)
	if started.OutputFile != "jobs/a.log" {
		t.Fatalf("started line: %+v", started)
	}
	deadline := time.Now().Add(5 * time.Second)
	for b.read("jobs/a.log") != "one\n" {
		if time.Now().After(deadline) {
			t.Fatalf("output file while running: %q", b.read("jobs/a.log"))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(b.path("jobs/a.json")); err == nil {
		t.Fatal("result file exists before the command ended")
	}
	r := b.wait("a", "")
	if b.read("jobs/a.log") != "one\ntwo\n" {
		t.Fatalf("output file: %q", b.read("jobs/a.log"))
	}
	var fromFile Result
	if err := json.Unmarshal([]byte(b.read("jobs/a.json")), &fromFile); err != nil || fromFile != r {
		t.Fatalf("result file %+v (%v) differs from outbox line %+v", fromFile, err, r)
	}
}

func TestHeadTailKeepsCharactersWhole(t *testing.T) {
	h := newHeadTail(64)
	for i := 0; i < 200; i++ {
		h.write([]byte("日本語✓"))
	}
	text, truncated := h.render("")
	if !truncated || len(text) > 64 || strings.ContainsRune(text, '\uFFFD') {
		t.Fatalf("truncated=%v len=%d text=%q", truncated, len(text), text)
	}
}

func TestJobFileNames(t *testing.T) {
	for id, want := range map[string]string{"build-1": "build-1", "a.b_c": "a.b_c", "0": "0"} {
		if got := jobFileName(id); got != want {
			t.Errorf("jobFileName(%q) = %q, want %q", id, got, want)
		}
	}
	seen := map[string]string{}
	for _, id := range []string{"../../x", "..", ".", "a/b", `a\b`, "Build", "build", "nul", "com1.txt", "a.", "_h_x", "", " ", "a:b", strings.Repeat("a", 65)} {
		name := jobFileName(id)
		if id != "build" && !strings.HasPrefix(name, "_h_") {
			t.Errorf("jobFileName(%q) = %q, want a hashed name", id, name)
		}
		if strings.ContainsAny(name, `/\:`) || name != filepath.Base(name) {
			t.Errorf("jobFileName(%q) = %q is not a plain file name", id, name)
		}
		if other, dup := seen[name]; dup {
			t.Errorf("%q and %q share the file name %q", id, other, name)
		}
		seen[name] = id
	}
}

func TestHostileIDStaysInsideJobsDir(t *testing.T) {
	b := newBus(t)
	b.start()
	b.request("../../escape", "echo hi")
	r := b.wait("../../escape", "")
	if r.Status != statusDone || !strings.HasPrefix(r.OutputFile, "jobs/_h_") {
		t.Fatalf("unexpected result: %+v", r)
	}
	if b.read(r.OutputFile) != "hi\n" {
		t.Fatalf("output file %q: %q", r.OutputFile, b.read(r.OutputFile))
	}
	parent := filepath.Dir(filepath.Dir(b.dir))
	for _, p := range []string{filepath.Join(parent, "escape.log"), filepath.Join(parent, "escape.json"), filepath.Join(filepath.Dir(b.dir), "escape.log")} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("%s was written outside the pmq directory", p)
		}
	}
}

// --- status file ---

func TestStatusFile(t *testing.T) {
	b := newBus(t)
	stop := b.start()
	b.request("a", "sleep 3")
	b.wait("a", statusStarted)
	b.settle()
	first := b.status()
	cwd, _ := os.Getwd()
	if first.State != "running" || first.PID != os.Getpid() || first.Version != version || first.OS == "" ||
		first.Shell != shellSh || first.Cwd != cwd || first.DefaultTimeout != "10s" || first.MaxOutput != 1<<20 ||
		first.MaxOutputLimit != 1<<20 || first.BgJobs != 4 || first.Started == "" || len(first.Running) != 1 || first.Running[0] != "a" {
		t.Fatalf("status: %+v", first)
	}
	// The heartbeat advances while a command runs.
	deadline := time.Now().Add(5 * time.Second)
	for b.status().Heartbeat == first.Heartbeat {
		if time.Now().After(deadline) {
			t.Fatal("heartbeat did not advance")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(b.lines("a")) != 1 {
		t.Fatal("the command ended before the heartbeat was checked")
	}
	if !b.status().alive() {
		t.Fatalf("status not alive: %+v", b.status())
	}
	b.wait("a", "")
	stop()
	if s := b.status(); s.State != "stopped" || s.alive() || len(s.Running) != 0 {
		t.Fatalf("status after stop: %+v", s)
	}
}

// --- cancel ---

func TestCancelRunning(t *testing.T) {
	b := newBus(t)
	b.start()
	b.request("a", "echo begun; sleep 60")
	b.request("b", "echo next")
	b.wait("a", statusStarted)
	for b.read("jobs/a.log") == "" {
		time.Sleep(5 * time.Millisecond)
	}
	begin := time.Now()
	b.send(Request{ID: "c1", Cancel: "a"})
	r := b.wait("a", "")
	if took := time.Since(begin); took > 2*time.Second {
		t.Fatalf("cancel took %v", took)
	}
	if r.Status != statusCancelled || r.Exit != -1 || r.Output != "begun\n" {
		t.Fatalf("unexpected result: %+v", r)
	}
	if c := b.wait("c1", ""); c.Status != statusDone || !strings.Contains(c.Output, "running") {
		t.Fatalf("cancel request: %+v", c)
	}
	if r := b.wait("b", ""); r.Output != "next\n" {
		t.Fatalf("unexpected result: %+v", r)
	}
	b.settle()
	if n := len(b.lines("c1")); n != 1 {
		t.Fatalf("want 1 line for the cancel request, got %d", n)
	}
	if n := len(b.lines("a")); n != 2 {
		t.Fatalf("want 2 lines for a, got %d", n)
	}
}

func TestCancelQueuedUnknownAndFinished(t *testing.T) {
	b := newBus(t)
	counter := b.path("counter")
	b.start()
	b.request("a", "sleep 1")
	b.request("b", "echo b >> "+counter)
	b.send(Request{ID: "c-queued", Cancel: "b"})
	b.send(Request{ID: "c-unknown", Cancel: "nobody"})
	if r := b.wait("b", ""); r.Status != statusCancelled || r.Exit != -1 {
		t.Fatalf("queued target: %+v", r)
	}
	if c := b.wait("c-queued", ""); c.Status != statusDone {
		t.Fatalf("cancel of queued: %+v", c)
	}
	if c := b.wait("c-unknown", ""); c.Status != statusFailed || !strings.Contains(c.Output, "no request with id") {
		t.Fatalf("cancel of unknown: %+v", c)
	}
	b.wait("a", "")
	b.send(Request{ID: "c-finished", Cancel: "a"})
	if c := b.wait("c-finished", ""); c.Status != statusFailed || !strings.Contains(c.Output, "already ended") {
		t.Fatalf("cancel of finished: %+v", c)
	}
	b.settle()
	if b.countLines(counter) != 0 {
		t.Fatal("a cancelled request ran")
	}
	if ls := b.lines("b"); len(ls) != 1 {
		t.Fatalf("want only a final line for b, got %+v", ls)
	}
	if n := len(b.lines("a")); n != 2 {
		t.Fatalf("cancel changed a finished request: %d lines", n)
	}
}

func TestOperatorCancel(t *testing.T) {
	b := newBus(t)
	b.start()
	b.request("a", "sleep 60")
	b.wait("a", statusStarted)
	b.act(Action{Kind: "cancel", ID: "a"})
	if r := b.wait("a", ""); r.Status != statusCancelled {
		t.Fatalf("unexpected result: %+v", r)
	}
}

// --- per-request options ---

func TestRequestOptions(t *testing.T) {
	b := newBus(t)
	sub := b.path("sub dir")
	os.Mkdir(sub, 0o755)
	b.cfg.MaxTimeout = 2 * time.Second
	b.start()

	b.send(Request{ID: "timeout", Cmd: "sleep 30", Timeout: "200ms"})
	if r := b.wait("timeout", ""); r.Status != statusTimeout || r.DurationMS > 5000 {
		t.Errorf("timeout: %+v", r)
	}
	b.send(Request{ID: "max-timeout", Cmd: "sleep 30", Timeout: "1h"})
	if r := b.wait("max-timeout", ""); r.Status != statusTimeout || r.DurationMS > 8000 {
		t.Errorf("max timeout: %+v", r)
	}
	b.send(Request{ID: "cwd", Cmd: "echo here > marker", Cwd: sub})
	if r := b.wait("cwd", ""); r.Status != statusDone || b.read("sub dir/marker") != "here\n" {
		t.Errorf("cwd: %+v", r)
	}
	b.send(Request{ID: "env", Cmd: `echo "$PMQ_A|$PMQ_B"`, Env: map[string]string{"PMQ_A": "one two", "PMQ_B": `"q"`}})
	if r := b.wait("env", ""); r.Output != "one two|\"q\"\n" {
		t.Errorf("env: %+v", r)
	}
	b.send(Request{ID: "shell", Cmd: `echo "${BASH_VERSION:+bash}"`, Shell: shellBash})
	if r := b.wait("shell", ""); r.Output != "bash\n" {
		t.Errorf("shell: %+v", r)
	}
	b.send(Request{ID: "max-output", Cmd: "head -c 5000 /dev/zero | tr '\\0' x", MaxOutput: 300})
	if r := b.wait("max-output", ""); !r.Truncated || len(r.Output) > 300 || r.OutputBytes != 5000 {
		t.Errorf("max_output: truncated=%v len=%d bytes=%d", r.Truncated, len(r.Output), r.OutputBytes)
	}
	b.send(Request{ID: "max-output-limit", Cmd: "head -c 3000000 /dev/zero | tr '\\0' x", MaxOutput: 1 << 30})
	if r := b.wait("max-output-limit", ""); !r.Truncated || len(r.Output) > 1<<20 || len(r.Output) < 1<<19 {
		t.Errorf("max_output above the limit: truncated=%v len=%d", r.Truncated, len(r.Output))
	}
	b.send(Request{ID: "stdin", Cmd: "cat", Stdin: "from stdin\n"})
	if r := b.wait("stdin", ""); r.Output != "from stdin\n" {
		t.Errorf("stdin: %+v", r)
	}
}

func TestBadOptionsFailWithoutRunning(t *testing.T) {
	b := newBus(t)
	counter := b.path("counter")
	cmd := "echo ran >> " + counter
	b.start()
	for id, req := range map[string]Request{
		"bad-timeout":  {Cmd: cmd, Timeout: "soon"},
		"neg-timeout":  {Cmd: cmd, Timeout: "-1s"},
		"bad-cwd":      {Cmd: cmd, Cwd: b.path("no such dir")},
		"bad-shell":    {Cmd: cmd, Shell: "fish"},
		"bad-output":   {Cmd: cmd, MaxOutput: -1},
		"bad-env-name": {Cmd: cmd, Env: map[string]string{"A=B": "x"}},
	} {
		req.ID = id
		b.send(req)
		r := b.wait(id, "")
		if r.Status != statusFailed || r.Exit != -1 || !strings.HasPrefix(r.Output, "pmq: bad ") {
			t.Errorf("%s: %+v", id, r)
		}
		if n := len(b.lines(id)); n != 1 {
			t.Errorf("%s: want 1 outbox line, got %d", id, n)
		}
	}
	b.request("ok", "echo fine")
	b.wait("ok", "")
	if b.countLines(counter) != 0 {
		t.Fatal("a request with bad options ran")
	}
}

// --- background jobs ---

func TestBackgroundRunsBesideTheQueue(t *testing.T) {
	b := newBus(t)
	b.start()
	b.send(Request{ID: "bg", Cmd: "echo bg; sleep 60", Bg: true})
	b.request("fg1", "echo one")
	b.request("fg2", "echo two")
	b.wait("bg", statusStarted)
	if r := b.wait("fg2", ""); r.Output != "two\n" {
		t.Fatalf("unexpected result: %+v", r)
	}
	if ls := b.lines("bg"); len(ls) != 1 {
		t.Fatalf("background job ended early: %+v", ls)
	}
	if s := b.status(); len(s.Running) != 1 || s.Running[0] != "bg" {
		// The status file is written just after the outbox; give it a moment.
		b.settle()
		if s = b.status(); len(s.Running) != 1 || s.Running[0] != "bg" {
			t.Fatalf("status: %+v", s)
		}
	}
	b.send(Request{ID: "c", Cancel: "bg"})
	if r := b.wait("bg", ""); r.Status != statusCancelled || r.Output != "bg\n" {
		t.Fatalf("unexpected result: %+v", r)
	}
}

func TestBackgroundJobsAreCapped(t *testing.T) {
	b := newBus(t)
	b.cfg.Jobs = 2
	b.start()
	for _, id := range []string{"b1", "b2", "b3"} {
		b.send(Request{ID: id, Cmd: "sleep 60", Bg: true})
	}
	b.wait("b1", statusStarted)
	b.wait("b2", statusStarted)
	b.settle()
	if n := len(b.lines("b3")); n != 0 {
		t.Fatalf("third background job started over the cap: %d lines", n)
	}
	b.send(Request{ID: "c", Cancel: "b1"})
	b.wait("b1", "")
	b.wait("b3", statusStarted)
}

func TestStopInterruptsEverythingRunning(t *testing.T) {
	b := newBus(t)
	stop := b.start()
	b.send(Request{ID: "bg", Cmd: "sleep 60", Bg: true})
	b.request("fg", "sleep 60")
	b.wait("bg", statusStarted)
	b.wait("fg", statusStarted)
	stop()
	for _, id := range []string{"bg", "fg"} {
		if r := b.wait(id, ""); r.Status != statusInterrupted {
			t.Fatalf("%s: %+v", id, r)
		}
	}
}

// --- approval ---

func TestApproval(t *testing.T) {
	b := newBus(t)
	counter := b.path("counter")
	b.cfg.Approve = true
	b.cfg.Allow = []string{"echo allowed"}
	stop := b.start()

	b.request("no", "echo no >> "+counter)
	if p := b.wait("no", statusPending); p.Status != statusPending {
		t.Fatalf("pending line: %+v", p)
	}
	b.settle()
	if s := b.status(); !s.Approve || len(s.Pending) != 1 || s.Pending[0] != "no" {
		t.Fatalf("status: %+v", s)
	}
	b.act(Action{Kind: "reject", ID: "no"})
	if r := b.wait("no", ""); r.Status != statusRejected || r.Exit != -1 {
		t.Fatalf("rejected: %+v", r)
	}

	b.request("yes", "echo yes >> "+counter)
	b.wait("yes", statusPending)
	b.act(Action{Kind: "approve", ID: "yes"})
	if r := b.wait("yes", ""); r.Status != statusDone {
		t.Fatalf("approved: %+v", r)
	}
	if got := b.read("counter"); got != "yes\n" {
		t.Fatalf("counter = %q", got)
	}

	// The allowlist skips the prompt, but not for a chained command.
	b.request("allowed", "echo allowed words")
	if r := b.wait("allowed", ""); r.Output != "allowed words\n" {
		t.Fatalf("allowed: %+v", r)
	}
	if ls := b.lines("allowed"); ls[0].Status != statusStarted {
		t.Fatalf("an allowed command waited for approval: %+v", ls)
	}
	b.request("chained", "echo allowed; echo sneaky >> "+counter)
	b.wait("chained", statusPending)

	// A pending request survives a restart and runs once approval is off.
	stop()
	b.cfg.Approve = false
	b.start()
	if r := b.wait("chained", ""); r.Status != statusDone {
		t.Fatalf("after restart: %+v", r)
	}
	if n := len(b.lines("no")); n != 2 {
		t.Fatalf("want pending+rejected for the refused request, got %d lines", n)
	}
}

func TestApprovalModeToggleAndPause(t *testing.T) {
	b := newBus(t)
	b.start()
	b.act(Action{Kind: "approve_mode", On: true})
	b.settle()
	b.request("a", "echo a")
	b.wait("a", statusPending)
	b.act(Action{Kind: "approve_mode", On: false})
	if r := b.wait("a", ""); r.Status != statusDone {
		t.Fatalf("unexpected result: %+v", r)
	}
	b.act(Action{Kind: "pause", On: true})
	b.settle()
	b.request("b", "echo b")
	b.settle()
	if n := len(b.lines("b")); n != 0 {
		t.Fatalf("a paused daemon started a command: %d lines", n)
	}
	b.act(Action{Kind: "pause", On: false})
	b.wait("b", statusDone)
}

// --- one daemon per folder ---

func TestSecondDaemonIsRefused(t *testing.T) {
	b := newBus(t)
	stop := b.start()
	b.request("a", "echo a")
	b.wait("a", "")
	err := Run(context.Background(), b.cfg)
	if err == nil || !strings.Contains(err.Error(), "already serving") {
		t.Fatalf("second daemon: %v", err)
	}
	stop()
	// The lock file is still there, but nobody holds it.
	if _, err := os.Stat(b.path(lockName)); err != nil {
		t.Fatal(err)
	}
	b.start()
	b.request("b", "echo b")
	b.wait("b", statusDone)
}

// --- clean ---

func TestClean(t *testing.T) {
	b := newBus(t)
	counter := b.path("counter")
	b.start()
	b.request("a", "echo a >> "+counter)
	b.wait("a", "")

	// Busy: refused without force.
	b.request("slow", "sleep 60")
	b.wait("slow", statusStarted)
	b.send(Request{ID: "z1", Clean: true})
	if r := b.wait("z1", ""); r.Status != statusFailed || !strings.Contains(r.Output, "1 running") {
		t.Fatalf("clean while busy: %+v", r)
	}

	b.request("queued", "echo queued >> "+counter)
	b.send(Request{ID: "z2", Clean: true, Force: true})
	r := b.wait("z2", "")
	if r.Status != statusDone || !strings.Contains(r.Output, "epoch 1") {
		t.Fatalf("forced clean: %+v", r)
	}
	// The new outbox holds only the clean's own line.
	if all := b.outbox(); len(all) != 1 || all[0].ID != "z2" {
		t.Fatalf("outbox after clean: %+v", all)
	}
	if b.read(inboxName) != "" {
		t.Fatalf("inbox after clean: %q", b.read(inboxName))
	}
	dirs, _ := filepath.Glob(b.path("archive/*"))
	if len(dirs) != 1 {
		t.Fatalf("archive folders: %v", dirs)
	}
	old := filepath.ToSlash(dirs[0])
	archived := string(mustRead(t, old+"/"+outboxName))
	for _, want := range []string{`"id":"a","status":"done"`, `"id":"slow","status":"cancelled"`, `"id":"queued","status":"cancelled"`} {
		if !strings.Contains(archived, want) {
			t.Errorf("archived outbox lacks %s:\n%s", want, archived)
		}
	}
	if !strings.Contains(string(mustRead(t, old+"/"+inboxName)), `"id":"slow"`) {
		t.Error("archived inbox lacks the old requests")
	}
	if _, err := os.Stat(old + "/jobs/a.log"); err != nil {
		t.Errorf("archived job file: %v", err)
	}
	if _, err := os.Stat(b.path("jobs/a.log")); err == nil {
		t.Error("old job file is still in jobs/")
	}
	if s := b.status(); s.Epoch != 1 {
		t.Errorf("status epoch = %d", s.Epoch)
	}

	// A new epoch: the old id runs again.
	b.request("a", "echo again >> "+counter)
	b.wait("a", statusDone)
	if got := b.read("counter"); got != "a\nagain\n" {
		t.Fatalf("counter = %q", got)
	}

	// Purge deletes instead of archiving; the operator can clean too.
	b.act(Action{Kind: "clean", Purge: true})
	deadline := time.Now().Add(5 * time.Second)
	for b.status().Epoch != 2 {
		if time.Now().After(deadline) {
			t.Fatalf("operator clean did not happen: %+v", b.status())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if dirs, _ := filepath.Glob(b.path("archive/*")); len(dirs) != 1 {
		t.Fatalf("purge archived something: %v", dirs)
	}
}

func TestEpochSurvivesRestart(t *testing.T) {
	b := newBus(t)
	stop := b.start()
	b.send(Request{ID: "z", Clean: true})
	b.wait("z", "")
	stop()
	b.start()
	b.request("a", "echo a")
	b.wait("a", "")
	if s := b.status(); s.Epoch != 1 {
		t.Fatalf("epoch after restart = %d", s.Epoch)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// --- log ---

func TestLogFileRotates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.log")
	r, err := openRotating(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	line := []byte(strings.Repeat("x", 39) + "\n")
	for i := 0; i < 5; i++ {
		r.Write(line)
	}
	r.Close()
	cur, old := mustRead(t, path), mustRead(t, path+".1")
	if len(cur) != 40 || len(old) != 80 {
		t.Fatalf("current %d bytes, previous %d bytes", len(cur), len(old))
	}
}

func TestPrettyLogLine(t *testing.T) {
	var plain, coloured strings.Builder
	for w, color := range map[*strings.Builder]bool{&plain: false, &coloured: true} {
		log := slog.New(newPrettyHandler(w, color))
		log.Info("command_done", "id", "t 1", "status", statusFailed, "exit", 3, "empty", "")
		log.Debug("hidden")
	}
	line := plain.String()
	if !regexp.MustCompile(`^\d\d:\d\d:\d\d INFO  command_done   id="t 1" status=failed exit=3\n$`).MatchString(line) {
		t.Fatalf("plain line: %q", line)
	}
	if c := coloured.String(); !strings.Contains(c, ansiRed+"failed"+ansiReset) || strings.Contains(plain.String(), "\x1b") {
		t.Fatalf("coloured line: %q", c)
	}
}

func TestApprovalPromptOnTerminal(t *testing.T) {
	b := newBus(t)
	counter := b.path("counter")
	b.cfg.Approve = true
	var prompt syncBuffer
	// The operator answers yes to the first question and anything else to the second.
	b.cfg.OnEvent = approveOnTerminal(strings.NewReader("y\n"), &prompt, b.actions)
	b.start()
	b.request("first", "echo first >> "+counter)
	if r := b.wait("first", ""); r.Status != statusDone {
		t.Fatalf("approved: %+v", r)
	}
	b.request("second", "echo second >> "+counter)
	if r := b.wait("second", ""); r.Status != statusRejected {
		t.Fatalf("unanswered: %+v", r)
	}
	if got := b.read("counter"); got != "first\n" {
		t.Fatalf("counter = %q", got)
	}
	if p := prompt.String(); !strings.Contains(p, `approve "first"?  echo first >> `) || !strings.Contains(p, "[y/N]") {
		t.Fatalf("prompt: %q", p)
	}
}
