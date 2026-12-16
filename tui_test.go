package main

import (
	"bytes"
	"context"
	"fmt"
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
	special := map[string]rune{"enter": tea.KeyEnter, "esc": tea.KeyEscape, "tab": tea.KeyTab, "up": tea.KeyUp, "down": tea.KeyDown,
		"left": tea.KeyLeft, "right": tea.KeyRight, "backspace": tea.KeyBackspace, "pgdown": tea.KeyPgDown, "pgup": tea.KeyPgUp, "home": tea.KeyHome, "end": tea.KeyEnd}
	switch {
	case s == "space":
		return tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
	case s == "shift+tab":
		return tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}
	case strings.HasPrefix(s, "ctrl+"):
		return tea.KeyPressMsg{Code: rune(s[5]), Mod: tea.ModCtrl}
	case special[s] != 0:
		return tea.KeyPressMsg{Code: special[s]}
	}
	return tea.KeyPressMsg{Code: []rune(s)[0], Text: s}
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

// press sends keys and returns the command the last one produced.
func (u *tui) press(keys ...string) tea.Cmd {
	var cmd tea.Cmd
	for _, k := range keys {
		_, cmd = u.m.Update(key(k))
	}
	return cmd
}

// typed sends each character of s as a key.
func (u *tui) typed(s string) {
	for _, r := range s {
		if r == ' ' {
			u.press("space")
		} else {
			u.press(string(r))
		}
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

func (u *tui) has(wants ...string) {
	u.t.Helper()
	s := u.screen()
	for _, want := range wants {
		if !strings.Contains(s, want) {
			u.t.Errorf("screen lacks %q:\n%s", want, s)
			return
		}
	}
}

func (u *tui) lacks(wants ...string) {
	u.t.Helper()
	s := u.screen()
	for _, want := range wants {
		if strings.Contains(s, want) {
			u.t.Errorf("screen has %q:\n%s", want, s)
			return
		}
	}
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

// selected is the id under the cursor of the focused panel.
func (u *tui) selected() string {
	p := u.m.panel
	if i := u.m.cursor(p); i >= 0 && (p == panelQueue || p == panelHistory) {
		return u.m.items(p)[i].ID
	}
	return ""
}

func TestTUIPanels(t *testing.T) {
	u := newTUI(t, 110, 30)
	u.has("[1] Status", "[2] Queue", "[3] History", "[4] Events", "no requests yet", "nothing waiting or running", "Nothing here yet.")
	u.job("build-1", "go build ./...", statusDone)
	u.job("test-1", "go test ./...", statusStarted)
	u.job("lint-1", "golangci-lint run", statusQueued)
	u.job("old-fail", "false", statusFailed)
	u.has("▶ test-1", "· lint-1", "✓ build-1", "✗ old-fail", "1 running", "1 queued", "1 done", "1 failed", "1 of 2", "$ go test ./...")
	if q, h := u.m.items(panelQueue), u.m.items(panelHistory); len(q) != 2 || q[0].ID != "test-1" || len(h) != 2 || h[0].ID != "old-fail" {
		t.Fatalf("queue %v, history %v", q, h)
	}
	// A request that ends moves from the Queue to the top of History.
	u.job("test-1", "", statusFailed)
	if q, h := u.m.items(panelQueue), u.m.items(panelHistory); len(q) != 1 || len(h) != 3 || h[0].ID != "test-1" || h[0].Cmd != "go test ./..." || h[1].ID != "old-fail" {
		t.Fatalf("queue %v, history %v", q, h)
	}
	// With the Queue empty, the main view shows the newest finished request.
	u.job("lint-1", "", statusDone)
	u.has("nothing waiting or running", "$ golangci-lint run")
}

func TestTUIFocus(t *testing.T) {
	u := newTUI(t, 110, 30)
	u.job("a", "echo a", statusDone)
	u.m.Update(logMsg("12:00:00 INFO  command_done   id=a status=done"))
	at := func(panel int, inMain bool) {
		t.Helper()
		if u.m.panel != panel || u.m.inMain != inMain {
			t.Fatalf("focus is panel %d (main %v), want %d (main %v)", u.m.panel, u.m.inMain, panel, inMain)
		}
	}
	at(panelQueue, false)
	u.press("3")
	at(panelHistory, false)
	u.press("l")
	at(panelEvents, false)
	u.has("Event", "event 1 of 1", "command_done   id=a status=done")
	u.press("tab")
	at(panelStatus, false)
	u.has("folder", "approval   off", "requests   0 running, 0 pending, 0 queued, 1 finished")
	u.press("h")
	at(panelEvents, false)
	u.press("shift+tab", "left", "right")
	at(panelHistory, false)
	u.press("enter")
	at(panelHistory, true)
	u.press("h")
	at(panelHistory, false)
	u.press("enter", "esc")
	at(panelHistory, false)
	u.press("enter", "1")
	at(panelStatus, false)
	u.press("4")
	at(panelEvents, false)
}

func TestTUIMotions(t *testing.T) {
	u := newTUI(t, 110, 30)
	for i := 1; i <= 40; i++ {
		u.job(fmt.Sprintf("j%02d", i), "echo", statusDone)
	}
	u.press("3")
	want := func(id string, keys ...string) {
		t.Helper()
		u.press(keys...)
		if got := u.selected(); got != id {
			t.Fatalf("after %v the selection is %q, want %q", keys, got, id)
		}
		u.screen()
	}
	want("j40")                // newest first
	want("j39", "j")           //
	want("j40", "k", "k")      // stops at the top
	want("j01", "G")           //
	want("j40", "g", "g")      //
	want("j34", "6", "j")      // a count
	want("j28", "6", "down")   //
	want("j33", "5", "k")      //
	want("j34", "7", "G")      // a count before G is a row
	want("j01", "9", "9", "G") // past the end is the end
	want("j40", "g", "g")
	want("", "1", "5", "j")    // a panel key, then 5j: 1-4 never start a count
	want("j40", "3")           // and each panel keeps its own cursor
	want("j01", "5", "1", "j") // digits after the first belong to the count
	want("j01", ">")
	want("j40", "<")
	want("j01", "end")
	want("j40", "home")
	rows := u.m.rows[panelHistory]
	want(fmt.Sprintf("j%02d", 40-rows), "ctrl+f")
	want("j40", "ctrl+b")
	want(fmt.Sprintf("j%02d", 40-rows), "pgdown")
	top := u.m.top[panelHistory]
	if top == 0 {
		t.Fatal("the list did not scroll")
	}
	row := func(i int) string { return fmt.Sprintf("j%02d", 40-i) }
	want(row(top), "H")
	want(row(top+rows-1), "L")
	want(row(top+(rows-1)/2), "M")
	// "g" alone does nothing, and a key that is not part of a sequence drops it.
	before := u.selected()
	want(before, "g", "x")
	want(before, "9", "esc") // esc is not a motion: the count is dropped
	want("j40", "g", "g")
}

func TestTUIMainViewScrolls(t *testing.T) {
	b := newBus(t)
	b.start()
	b.request("long", "seq 1 300")
	b.wait("long", "")
	u := newTUI(t, 110, 30)
	u.m.dir = b.dir
	u.job("long", "seq 1 300", statusDone)
	u.has("300", "100%")
	end := u.m.out.YOffset()
	// From a list, ctrl+u and ctrl+d scroll the main view, as in lazygit.
	u.press("ctrl+u")
	half := u.m.out.Height() / 2
	if got := u.m.out.YOffset(); got != end-half || u.m.follow {
		t.Fatalf("after ctrl+u: offset %d, want %d (follow %v)", got, end-half, u.m.follow)
	}
	u.has("f follows")
	u.press("ctrl+d")
	if u.m.out.YOffset() != end || !u.m.follow {
		t.Fatalf("after ctrl+d: offset %d, want %d", u.m.out.YOffset(), end)
	}
	// Focused, the motions apply to the text.
	u.press("enter", "g", "g")
	if u.m.out.YOffset() != 0 {
		t.Fatalf("gg in the main view: offset %d", u.m.out.YOffset())
	}
	u.press("5", "j")
	if u.m.out.YOffset() != 5 {
		t.Fatalf("5j in the main view: offset %d", u.m.out.YOffset())
	}
	u.press("G")
	if u.m.out.YOffset() != end || !u.m.follow {
		t.Fatalf("G in the main view: offset %d", u.m.out.YOffset())
	}
	u.press("k", "f")
	if u.m.out.YOffset() != end {
		t.Fatalf("f did not return to the end: offset %d", u.m.out.YOffset())
	}

	// Search: smartcase, n and N, and a miss.
	u.press("/")
	u.typed("25")
	u.has("/25")
	u.press("enter")
	u.has("13 matches; n and N move between them") // 25, 125, 225, 250-259
	first := u.m.out.YOffset()
	u.press("n")
	if u.m.out.YOffset() == first {
		t.Fatal("n did not move")
	}
	u.press("N")
	if u.m.out.YOffset() != first {
		t.Fatalf("N did not go back: %d, want %d", u.m.out.YOffset(), first)
	}
	u.press("esc", "esc") // leave the main view, then clear the search
	if u.m.search != "" {
		t.Fatalf("search not cleared: %q", u.m.search)
	}
	u.press("enter", "/")
	u.typed("nope")
	u.press("enter")
	u.has("not found: nope")
}

func TestTUIActions(t *testing.T) {
	u := newTUI(t, 110, 30)
	u.job("run", "sleep 60", statusStarted)
	u.job("wait", "rm -rf build", statusPending)
	u.job("old", "echo old", statusDone)

	// Running: space does nothing, d cancels after a question.
	u.press("space")
	u.noAction()
	u.has("d cancel")
	u.lacks("space approve")
	u.press("d")
	u.has("Cancel", "$ sleep 60", "Its whole process tree is killed.", "enter yes · esc no")
	u.noAction()
	u.press("esc")
	u.noAction()
	u.lacks("Its whole process tree is killed.")
	u.press("d", "j") // any other key leaves the question open
	u.has("Its whole process tree is killed.")
	u.press("enter")
	if a := u.action(); a.Kind != "cancel" || a.ID != "run" {
		t.Fatalf("action: %+v", a)
	}

	// Pending: space approves at once, d rejects after a question.
	u.press("j")
	u.m.noteUntil = time.Time{}
	u.has("space approve", "d reject")
	u.press("space")
	if a := u.action(); a.Kind != "approve" || a.ID != "wait" {
		t.Fatalf("action: %+v", a)
	}
	u.press("d", "n")
	u.noAction()
	u.press("d", "y")
	if a := u.action(); a.Kind != "reject" || a.ID != "wait" {
		t.Fatalf("action: %+v", a)
	}

	// Finished: neither applies. The old keys are gone.
	u.press("3", "d", "space", "c")
	u.noAction()
	u.lacks("d cancel", "d reject", "space approve")

	u.press("a")
	if a := u.action(); a.Kind != "approve_mode" || !a.On {
		t.Fatalf("action: %+v", a)
	}
	u.press("p")
	if a := u.action(); a.Kind != "pause" || !a.On {
		t.Fatalf("action: %+v", a)
	}
	u.m.Update(eventMsg(Event{Kind: "state", State: DaemonState{Paused: true, Approve: true}}))
	u.has("PAUSED", "APPROVE")
	u.press("p")
	if a := u.action(); a.Kind != "pause" || a.On {
		t.Fatalf("action: %+v", a)
	}

	u.press("C")
	u.has("Clean", "2 unfinished requests will be cancelled first.")
	u.press("esc")
	u.noAction()
	u.press("C", "enter")
	if a := u.action(); a.Kind != "clean" || !a.Force {
		t.Fatalf("action: %+v", a)
	}
	u.m.Update(eventMsg(Event{Kind: "clean", State: DaemonState{Epoch: 1}}))
	u.has("queue cleaned; this is epoch 1", "nothing finished yet")

	// Quit asks first while something runs.
	u.job("b", "sleep 60", statusStarted)
	if cmd := u.press("q"); cmd != nil {
		t.Fatal("q quit at once although a command is running")
	}
	u.has("Quit", "1 command still running.")
	if cmd := u.press("esc", "q", "enter"); cmd == nil {
		t.Fatal("confirming did not quit")
	}
	u.job("b", "", statusDone)
	if cmd := u.press("q"); cmd == nil {
		t.Fatal("q did not quit with nothing running")
	}
}

func TestTUIRunAgainAndCommandLine(t *testing.T) {
	b := newBus(t)
	b.start()
	b.settle()
	u := newTUI(t, 110, 30)
	u.m.dir = b.dir
	inbox := func(want string) {
		t.Helper()
		if !strings.Contains(b.read(inboxName), want) {
			t.Fatalf("inbox lacks %s:\n%s", want, b.read(inboxName))
		}
	}
	u.job("orig", "echo again", statusDone)
	u.press("3", "r")
	inbox(`"cmd":"echo again"`)
	u.has("queued as t-")

	run := func(line string) tea.Cmd {
		u.press(":")
		u.typed(line)
		u.has(":" + line)
		return u.press("enter")
	}
	run("run echo one two")
	inbox(`"cmd":"echo one two"}`)
	run("!echo bang")
	inbox(`"cmd":"echo bang"}`)
	run("bg sleep 1")
	inbox(`"cmd":"sleep 1","bg":true}`)

	for line, want := range map[string]Action{
		"cancel orig": {Kind: "cancel", ID: "orig"},
		"clean":       {Kind: "clean"},
		"clean!":      {Kind: "clean", Force: true},
		"pause":       {Kind: "pause", On: true},
		"resume":      {Kind: "pause"},
		"approve on":  {Kind: "approve_mode", On: true},
		"approve off": {Kind: "approve_mode"},
	} {
		run(line)
		if a := u.action(); a != want {
			t.Errorf(":%s sent %+v, want %+v", line, a, want)
		}
	}
	for line, want := range map[string]string{
		"run":       ":run needs a command",
		"cancel":    ":cancel needs an id",
		"approve":   ":approve needs on or off",
		"frobulate": "not a command: frobulate",
		"help":      ":run CMD  :bg CMD",
	} {
		run(line)
		u.has(want)
		u.noAction()
	}
	for i := 1; i <= 20; i++ {
		u.job(fmt.Sprintf("h%02d", i), "echo", statusDone)
	}
	run("7")
	if got := u.selected(); got != "h14" {
		t.Fatalf(":7 selected %q", got)
	}
	// Leaving the line: esc, or backspace on an empty line.
	u.press(":", "q", "esc")
	u.press(":", "backspace")
	if u.m.mode != modeKeys {
		t.Fatal("still typing")
	}
	if cmd := run("q"); cmd == nil {
		t.Fatal(":q did not quit")
	}
	u.job("live", "sleep 60", statusStarted)
	if cmd := run("q"); cmd != nil {
		t.Fatal(":q quit although a command is running")
	}
	u.press("esc")
	run("clean")
	u.has("not cleaned: 1 unfinished request; :clean! cancels them first")
	u.noAction()
	if cmd := run("q!"); cmd == nil {
		t.Fatal(":q! did not quit")
	}
}

func TestTUIFilter(t *testing.T) {
	u := newTUI(t, 110, 30)
	u.job("build-1", "go build ./...", statusDone)
	u.job("test-1", "go test ./...", statusFailed)
	u.m.Update(logMsg("12:00:00 INFO  command_done   id=build-1"))
	u.m.Update(logMsg("12:00:01 INFO  command_done   id=test-1"))
	u.press("3", "/")
	u.typed("bui")
	u.has("/bui", "✓ build-1", "12:00:00")
	u.lacks("✗ test-1", "12:00:01")
	// Keys typed into the filter are not commands.
	u.press("d", "q", "C")
	u.noAction()
	if u.m.popup != nil {
		t.Fatal("a key typed into the filter opened a popup")
	}
	u.press("esc")
	u.has("✗ test-1")
	u.press("/")
	u.typed("fail")
	u.press("enter")
	u.has("/fail", "✗ test-1", "1 of 1")
	u.lacks("✓ build-1")
	u.press("esc") // outside the input, esc clears the filter
	u.has("✓ build-1")
}

func TestTUIYank(t *testing.T) {
	b := newBus(t)
	b.start()
	b.request("a", "echo the output")
	b.wait("a", "")
	u := newTUI(t, 110, 30)
	u.m.dir = b.dir
	u.job("a", "echo the output", statusDone)
	for _, c := range [][2]string{{"yy", "echo the output"}, {"yi", "a"}, {"yo", "the output\n"}} {
		keys, want := c[0], c[1]
		if cmd := u.press(string(keys[0]), string(keys[1])); cmd == nil {
			t.Fatalf("%s produced no clipboard command", keys)
		}
		if u.m.yanked != want {
			t.Errorf("%s yanked %q, want %q", keys, u.m.yanked, want)
		}
	}
	u.has("sent the output to the terminal's clipboard")
	u.m.yanked = ""
	if cmd := u.press("y", "x"); cmd != nil || u.m.yanked != "" {
		t.Fatal("y followed by another key yanked something")
	}
	// The half-typed sequence shows on the right, like vim's showcmd.
	u.m.noteUntil = time.Time{}
	u.press("y")
	if s := u.screen(); !strings.HasSuffix(strings.TrimRight(s, " "), "q quit  y") {
		t.Fatalf("pending key not shown:\n%s", s)
	}
}

func TestTUIKeyMenu(t *testing.T) {
	u := newTUI(t, 110, 40)
	u.job("p", "rm -rf build", statusPending)
	u.has(" space approve  d reject  r run again  y yank  enter view  1-4 panel  / filter  : command", "? keys  q quit")
	u.press("?")
	u.has("Keys", "space     approve", "d         reject", "yy        copy the command", "gg <      first", "enter run", "/ filter")
	u.lacks("d         cancel", "esc       back")
	// Filter the menu and run what is left.
	u.press("/")
	u.typed("approval")
	u.press("enter")
	u.has("/approval", "1 of 1", "a         approval mode on or off")
	u.press("enter")
	if a := u.action(); a.Kind != "approve_mode" || !a.On {
		t.Fatalf("action: %+v", a)
	}
	if u.m.popup != nil {
		t.Fatal("the menu stayed open")
	}
	// The menu and the bottom line follow the context.
	u.press("enter", "?")
	u.has("esc       back", "/         search the text")
	u.lacks("/         filter")
	u.press("j", "j", "k", "G", "g", "esc")
	u.has("esc back", "/ search")
	u.press("1")
	u.lacks("space approve", "d reject")
}

func TestTUIZoomAndMouse(t *testing.T) {
	u := newTUI(t, 120, 30)
	for i := 1; i <= 5; i++ {
		u.job(fmt.Sprintf("q%d", i), "sleep 60", statusQueued)
	}
	normal := u.m.rects[panelQueue].w
	u.press("+")
	u.screen()
	if u.m.rects[panelQueue].w != 60 {
		t.Fatalf("half zoom: panel is %d wide", u.m.rects[panelQueue].w)
	}
	u.press("+")
	u.has("[2] Queue")
	u.lacks("[3] History", "[1] Status")
	if r := u.m.rects[panelQueue]; r.w != 120 || r.h != 29 || u.m.mainAt.h != 0 {
		t.Fatalf("full zoom: %+v, main %+v", r, u.m.mainAt)
	}
	u.press("enter")
	u.has("(full)")
	u.lacks("[2] Queue")
	u.press("_", "_", "esc")
	if u.m.zoom != zoomNormal || u.m.rects[panelQueue].w != normal {
		t.Fatalf("zoom did not return: %d, width %d", u.m.zoom, u.m.rects[panelQueue].w)
	}

	// A click selects the row under it and focuses its panel.
	r := u.m.rects[panelQueue]
	u.m.Update(tea.MouseClickMsg{X: r.x + 5, Y: r.y + 3, Button: tea.MouseLeft})
	if u.selected() != "q3" || u.m.panel != panelQueue {
		t.Fatalf("click selected %q in panel %d", u.selected(), u.m.panel)
	}
	e := u.m.rects[panelEvents]
	u.m.Update(tea.MouseClickMsg{X: e.x + 1, Y: e.y, Button: tea.MouseLeft})
	if u.m.panel != panelEvents || u.m.inMain {
		t.Fatalf("click on a panel's edge: panel %d", u.m.panel)
	}
	u.m.Update(tea.MouseClickMsg{X: u.m.mainAt.x + 3, Y: 4, Button: tea.MouseLeft})
	if !u.m.inMain {
		t.Fatal("click on the main view did not focus it")
	}
	u.m.Update(tea.MouseWheelMsg{X: r.x + 5, Y: r.y + 2, Button: tea.MouseWheelDown})
	if got := u.m.items(panelQueue)[u.m.cursor(panelQueue)].ID; got != "q4" {
		t.Fatalf("wheel over the queue selected %q", got)
	}
	u.m.Update(tea.MouseWheelMsg{X: r.x + 5, Y: r.y + 2, Button: tea.MouseWheelUp})
	if got := u.m.items(panelQueue)[u.m.cursor(panelQueue)].ID; got != "q3" {
		t.Fatalf("wheel up selected %q", got)
	}
}

func TestTUIOutputPane(t *testing.T) {
	b := newBus(t)
	b.start()
	b.request("a", "printf 'line %s\\n' 1 2 3; printf '\\033[31mred\\033[0m\\tend\\n'")
	b.wait("a", "")
	u := newTUI(t, 110, 30)
	u.m.dir = b.dir
	u.job("a", "printf ...", statusDone)
	u.has("line 1", "line 3", "red    end")
	// A request that never ran shows the daemon's message from its result file.
	b.send(Request{ID: "bad", Cmd: "true", Shell: "fish"})
	b.wait("bad", "")
	u.job("bad", "true", statusFailed)
	u.press("3")
	u.has(`pmq: bad "shell" "fish"`)
	u.press("1")
	u.has("daemon     running", "shell      sh")
}

func TestTUIFitsAnyWindow(t *testing.T) {
	for _, size := range [][2]int{{30, 10}, {40, 10}, {60, 16}, {79, 24}, {80, 24}, {110, 13}, {200, 60}, {53, 30}, {20, 5}} {
		u := newTUI(t, size[0], size[1])
		for i := 0; i < 40; i++ {
			u.job(strings.Repeat("id", i%12+1)+string(rune('a'+i%26)), strings.Repeat("a long command ", i%9), []string{statusDone, statusStarted, statusPending, statusFailed}[i%4])
			u.m.Update(logMsg(fmt.Sprintf("12:00:%02d INFO  command_done   id=%d %s", i, i, strings.Repeat("x", i*5))))
		}
		for _, keys := range [][]string{{}, {"1"}, {"2"}, {"3"}, {"4"}, {"enter"}, {"+"}, {"esc"}, {"+"}, {"3"}, {"?"}, {"j"}, {"esc"}, {"_"}, {"_"}, {"C"}, {"esc"}, {"2", "d"}, {"esc"}, {":"}, {"esc"}, {"/"}, {"a"}, {"enter"}, {"esc"}, {"G"}, {"7"}} {
			u.press(keys...)
			u.screen()
			if t.Failed() {
				t.Fatalf("window %dx%d, after %v", size[0], size[1], keys)
			}
		}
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
	// A few of the keys, on a real program: History, the key menu and back,
	// the command line, then quit.
	keys.Write([]byte("3?"))
	for !strings.Contains(ansi.Strip(screen.String()), "copy the command") {
		if time.Now().After(deadline) {
			t.Fatalf("the key menu never appeared:\n%s", ansi.Strip(screen.String()))
		}
		time.Sleep(20 * time.Millisecond)
	}
	keys.Write([]byte("\x1b"))
	time.Sleep(100 * time.Millisecond) // a lone escape is told from a sequence by a pause
	keys.Write([]byte(":run echo typed in the tui\r"))
	for !strings.Contains(b.read(inboxName), "typed in the tui") {
		if time.Now().After(deadline) {
			t.Fatal(":run did not queue a command")
		}
		time.Sleep(20 * time.Millisecond)
	}
	for !strings.Contains(b.read(outboxName), "typed in the tui\\n") {
		if time.Now().After(deadline) {
			t.Fatal("the command typed in the TUI never finished")
		}
		time.Sleep(20 * time.Millisecond)
	}
	keys.Write([]byte("q\r")) // enter answers the question q asks if the TUI still shows it running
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
