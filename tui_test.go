package main

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

func key(s string) tea.KeyPressMsg {
	switch s {
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "esc":
		return tea.KeyPressMsg{Code: tea.KeyEscape}
	case "tab":
		return tea.KeyPressMsg{Code: tea.KeyTab}
	case "up":
		return tea.KeyPressMsg{Code: tea.KeyUp}
	case "down":
		return tea.KeyPressMsg{Code: tea.KeyDown}
	}
	r := []rune(s)[0]
	return tea.KeyPressMsg{Code: r, Text: s}
}

// tui is a model with a window and helpers to drive it.
type tui struct {
	t       *testing.T
	m       *tuiModel
	actions chan Action
}

func newTUI(t *testing.T, w, h int) *tui {
	actions := make(chan Action, 16)
	u := &tui{t: t, m: newTUIModel(t.TempDir(), actions), actions: actions}
	u.m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	return u
}

func (u *tui) press(keys ...string) {
	for _, k := range keys {
		u.m.Update(key(k))
	}
}

func (u *tui) job(id, cmd, status string) {
	u.m.Update(eventMsg(Event{Kind: "job", State: u.m.state, Job: JobInfo{ID: id, Cmd: cmd, Kind: "cmd", Status: status, Name: jobFileName(id), Start: time.Now()}}))
}

// screen returns the rendered view without colours, after checking that it
// fills the window exactly.
func (u *tui) screen() string {
	u.t.Helper()
	raw := u.m.render()
	lines := strings.Split(raw, "\n")
	if len(lines) != u.m.height {
		u.t.Errorf("view has %d lines, window has %d", len(lines), u.m.height)
	}
	for i, l := range lines {
		if w := lipgloss.Width(l); w != u.m.width {
			u.t.Errorf("line %d is %d cells wide, window is %d: %q", i, w, u.m.width, ansi.Strip(l))
		}
	}
	return ansi.Strip(raw)
}

func (u *tui) action() Action {
	u.t.Helper()
	select {
	case a := <-u.actions:
		return a
	default:
		u.t.Fatal("no action was sent")
		return Action{}
	}
}

func (u *tui) noAction() {
	u.t.Helper()
	select {
	case a := <-u.actions:
		u.t.Fatalf("unexpected action %+v", a)
	default:
	}
}

func TestTUIShowsJobs(t *testing.T) {
	u := newTUI(t, 100, 24)
	if s := u.screen(); !strings.Contains(s, "no requests yet") || !strings.Contains(s, "Nothing here yet") {
		t.Fatalf("empty screen:\n%s", s)
	}
	u.job("build-1", "go build ./...", statusDone)
	u.job("test-1", "go test ./...", statusStarted)
	u.job("lint-1", "golangci-lint run", statusQueued)
	s := u.screen()
	for _, want := range []string{"✓ build-1", "▶ test-1", "· lint-1", "1 running", "1 queued", "1 done", "$ golangci-lint run", "Waiting in the queue."} {
		if !strings.Contains(s, want) {
			t.Errorf("screen lacks %q:\n%s", want, s)
		}
	}
	// An update to a known job replaces it.
	u.job("test-1", "", statusFailed)
	if s := u.screen(); !strings.Contains(s, "✗ test-1") || !strings.Contains(s, "go test ./...") || strings.Contains(s, "running") {
		t.Fatalf("after update:\n%s", s)
	}
}

func TestTUISelectionAndCancel(t *testing.T) {
	u := newTUI(t, 100, 24)
	u.job("a", "sleep 60", statusStarted)
	u.job("b", "echo b", statusDone)
	// The newest is selected; a finished request cannot be cancelled.
	u.press("c")
	u.noAction()
	u.press("up", "c")
	if a := u.action(); a.Kind != "cancel" || a.ID != "a" {
		t.Fatalf("action: %+v", a)
	}
	// Once the user has moved away from the end, new jobs do not steal the selection.
	u.job("c", "echo c", statusQueued)
	if j, _, _ := u.m.selected(); j.ID != "a" {
		t.Fatalf("selection moved to %q", j.ID)
	}
	u.press("G")
	u.job("d", "echo d", statusQueued)
	if j, _, _ := u.m.selected(); j.ID != "d" {
		t.Fatalf("selection did not follow the newest: %q", j.ID)
	}
}

func TestTUIApproval(t *testing.T) {
	u := newTUI(t, 100, 24)
	u.press("a")
	if a := u.action(); a.Kind != "approve_mode" || !a.On {
		t.Fatalf("action: %+v", a)
	}
	u.m.state.Approve = true
	u.job("p1", "rm -rf build", statusPending)
	u.job("p2", "echo two", statusPending)
	u.job("x", "echo x", statusDone)
	s := u.screen()
	if !strings.Contains(s, "APPROVE") || !strings.Contains(s, "2 waiting for approval") || !strings.Contains(s, "? p1") {
		t.Fatalf("screen:\n%s", s)
	}
	// With a finished request selected, y goes to the oldest waiting one.
	u.press("y")
	if a := u.action(); a.Kind != "approve" || a.ID != "p1" {
		t.Fatalf("action: %+v", a)
	}
	u.press("up", "n")
	if a := u.action(); a.Kind != "reject" || a.ID != "p2" {
		t.Fatalf("action: %+v", a)
	}
	u.press("a")
	if a := u.action(); a.Kind != "approve_mode" || a.On {
		t.Fatalf("action: %+v", a)
	}
}

func TestTUIFilter(t *testing.T) {
	u := newTUI(t, 100, 24)
	u.job("build-1", "go build ./...", statusDone)
	u.job("test-1", "go test ./...", statusFailed)
	u.press("/", "b", "u", "i")
	s := u.screen()
	if !strings.Contains(s, "/bui") || !strings.Contains(s, "build-1") || strings.Contains(s, "✗ test-1") {
		t.Fatalf("while typing:\n%s", s)
	}
	// Keys typed into the filter are not commands.
	u.press("c", "q")
	u.noAction()
	u.press("esc")
	if s := u.screen(); !strings.Contains(s, "✗ test-1") {
		t.Fatalf("after esc:\n%s", s)
	}
	u.press("/", "f", "a", "i", "l", "enter")
	if s := u.screen(); !strings.Contains(s, "filter: fail") || strings.Contains(s, "build-1") {
		t.Fatalf("status filter:\n%s", s)
	}
}

func TestTUICleanPauseQuitHelpTabs(t *testing.T) {
	u := newTUI(t, 100, 24)
	u.job("a", "sleep 60", statusStarted)

	u.press("C")
	if s := u.screen(); !strings.Contains(s, "Cancel 1 unfinished and archive the queue? y/n") {
		t.Fatalf("clean prompt:\n%s", s)
	}
	u.press("n")
	u.noAction()
	u.press("C", "y")
	if a := u.action(); a.Kind != "clean" || !a.Force {
		t.Fatalf("action: %+v", a)
	}
	u.m.Update(eventMsg(Event{Kind: "clean", State: DaemonState{Epoch: 1}}))
	if s := u.screen(); !strings.Contains(s, "queue cleaned; this is epoch 1") || strings.Contains(s, "sleep 60") {
		t.Fatalf("after clean:\n%s", s)
	}

	u.press("p")
	if a := u.action(); a.Kind != "pause" || !a.On {
		t.Fatalf("action: %+v", a)
	}
	u.m.Update(eventMsg(Event{Kind: "state", State: DaemonState{Paused: true}}))
	if s := u.screen(); !strings.Contains(s, "PAUSED") {
		t.Fatalf("paused:\n%s", s)
	}

	u.press("?")
	if s := u.screen(); !strings.Contains(s, "press any key to close the help") {
		t.Fatalf("help:\n%s", s)
	}
	u.press("x")

	u.m.Update(logMsg("12:00:00 INFO  command_start  id=a"))
	u.press("tab")
	if s := u.screen(); !strings.Contains(s, "command_start  id=a") {
		t.Fatalf("events tab:\n%s", s)
	}
	u.press("tab")

	// Quit asks first while something runs.
	u.job("b", "sleep 60", statusStarted)
	if _, cmd := u.m.Update(key("q")); cmd != nil {
		t.Fatal("q quit at once although a command is running")
	}
	if s := u.screen(); !strings.Contains(s, "1 running; they will be interrupted. Quit? y/n") {
		t.Fatalf("quit prompt:\n%s", s)
	}
	if _, cmd := u.m.Update(key("y")); cmd == nil {
		t.Fatal("y did not quit")
	}
}

func TestTUIOutputPane(t *testing.T) {
	b := newBus(t)
	b.start()
	b.request("a", "printf 'line %s\\n' 1 2 3; printf '\\033[31mred\\033[0m\\tend\\n'")
	b.wait("a", "")
	u := newTUI(t, 100, 24)
	u.m.dir = b.dir
	u.job("a", "printf ...", statusDone)
	s := u.screen()
	for _, want := range []string{"line 1", "line 3", "red    end"} {
		if !strings.Contains(s, want) {
			t.Errorf("screen lacks %q:\n%s", want, s)
		}
	}
	// A request that never ran shows the daemon's message from its result file.
	b.send(Request{ID: "bad", Cmd: "true", Shell: "fish"})
	b.wait("bad", "")
	u.job("bad", "true", statusFailed)
	if s := u.screen(); !strings.Contains(s, `pmq: bad "shell" "fish"`) {
		t.Fatalf("screen:\n%s", s)
	}
}

func TestTUIFitsAnyWindow(t *testing.T) {
	for _, size := range [][2]int{{30, 8}, {40, 10}, {80, 24}, {200, 60}, {53, 17}} {
		u := newTUI(t, size[0], size[1])
		for i := 0; i < 40; i++ {
			u.job(strings.Repeat("id", i%12+1)+string(rune('a'+i%26)), strings.Repeat("a long command ", i%9), []string{statusDone, statusStarted, statusPending, statusFailed}[i%4])
		}
		u.screen()
		u.press("enter")
		u.screen()
		u.press("esc", "?")
		u.screen()
		u.press("x", "tab")
		u.screen()
	}
}

// syncBuffer is a bytes.Buffer safe to write from the renderer's goroutine.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// The whole thing: a real program and a real daemon, with pipes for a terminal.
func TestTUIEndToEnd(t *testing.T) {
	b := newBus(t)
	in, keys := io.Pipe()
	var screen syncBuffer
	done := make(chan error, 1)
	go func() {
		done <- runTUI(context.Background(), b.cfg, b.actions, tea.WithInput(in), tea.WithOutput(&screen), tea.WithWindowSize(100, 24))
	}()
	deadline := time.Now().Add(10 * time.Second)
	for !b.status().alive() {
		if time.Now().After(deadline) {
			t.Fatal("the daemon did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	b.request("hello", "echo from the tui test")
	b.wait("hello", "")
	for !strings.Contains(ansi.Strip(screen.String()), "from the tui test") {
		if time.Now().After(deadline) {
			t.Fatalf("output never reached the screen:\n%s", ansi.Strip(screen.String()))
		}
		time.Sleep(20 * time.Millisecond)
	}
	keys.Write([]byte("q"))
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("q did not quit")
	}
	if s := b.status(); s.State != "stopped" {
		t.Fatalf("daemon state after quit: %q", s.State)
	}
	if !strings.Contains(b.read(logName), `"msg":"command_done"`) {
		t.Fatal("the log file lacks the events")
	}
}
