// The terminal UI: the daemon's state, live, with keys to steer it.
//
// The daemon runs in the same process. It reports through Config.OnEvent and
// the logger; the TUI answers through Config.Actions. Output is read from the
// job files, the same ones a caller reads.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
)

// Messages from the daemon to the TUI.
type (
	eventMsg   Event
	logMsg     string
	tickMsg    time.Time
	stoppedMsg struct{ err error }
)

const (
	tabJobs = iota
	tabEvents
)

type tuiModel struct {
	dir     string
	cwd     string
	actions chan<- Action
	started time.Time

	jobs  []JobInfo // in arrival order
	state DaemonState

	selID  string // id of the selected job
	stick  bool   // the selection stays on the newest job
	filter string
	input  textinput.Model
	typing bool // the filter is being edited

	tab         int
	focusOutput bool
	follow      bool // the output view stays at the end
	out         viewport.Model
	outKey      string // what out currently shows
	events      []string
	evView      viewport.Model

	width, height int
	confirm       string // "quit" or "clean" while asking
	help          bool
	note          string
	noteUntil     time.Time
	err           error // why the daemon stopped, if it did by itself
}

func newTUIModel(dir string, actions chan<- Action) *tuiModel {
	cwd, _ := os.Getwd()
	in := textinput.New()
	in.Prompt = "/"
	out := viewport.New()
	out.SoftWrap = true
	ev := viewport.New()
	ev.SoftWrap = true
	return &tuiModel{dir: dir, cwd: cwd, actions: actions, started: time.Now(), stick: true, follow: true, input: in, out: out, evView: ev}
}

func tick() tea.Cmd {
	return tea.Tick(200*time.Millisecond, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func (m *tuiModel) Init() tea.Cmd { return tick() }

// visible returns the jobs that match the filter.
func (m *tuiModel) visible() []JobInfo {
	if m.filter == "" {
		return m.jobs
	}
	f := strings.ToLower(m.filter)
	var out []JobInfo
	for _, j := range m.jobs {
		if strings.Contains(strings.ToLower(j.ID+"\x00"+j.Cmd+"\x00"+j.Status), f) {
			out = append(out, j)
		}
	}
	return out
}

// selected returns the selected job and its position among the visible ones.
func (m *tuiModel) selected() (JobInfo, int, bool) {
	vis := m.visible()
	for i, j := range vis {
		if j.ID == m.selID {
			return j, i, true
		}
	}
	if len(vis) == 0 {
		return JobInfo{}, -1, false
	}
	return vis[len(vis)-1], len(vis) - 1, true
}

func (m *tuiModel) move(delta int) {
	vis := m.visible()
	if len(vis) == 0 {
		return
	}
	_, i, _ := m.selected()
	i = max(0, min(len(vis)-1, i+delta))
	m.selID = vis[i].ID
	m.stick = i == len(vis)-1
	m.follow = true
	m.refreshOutput()
}

func (m *tuiModel) say(format string, args ...any) {
	m.note = fmt.Sprintf(format, args...)
	m.noteUntil = time.Now().Add(4 * time.Second)
}

func (m *tuiModel) send(a Action) {
	select {
	case m.actions <- a:
	default:
		m.say("the daemon is busy; try again")
	}
}

func (m *tuiModel) count(statuses ...string) int {
	n := 0
	for _, j := range m.jobs {
		for _, s := range statuses {
			if j.Status == s {
				n++
			}
		}
	}
	return n
}

func (m *tuiModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.layout()
		m.outKey = ""
		m.refreshOutput()
	case tickMsg:
		m.refreshOutput()
		return m, tick()
	case eventMsg:
		m.onEvent(Event(msg))
	case logMsg:
		m.events = append(m.events, string(msg))
		if len(m.events) > 1000 {
			m.events = m.events[len(m.events)-1000:]
		}
		atEnd := m.evView.AtBottom()
		m.evView.SetContent(strings.Join(m.events, "\n"))
		if atEnd {
			m.evView.GotoBottom()
		}
	case stoppedMsg:
		m.err = msg.err
		return m, tea.Quit
	case tea.KeyPressMsg:
		return m.onKey(msg)
	}
	return m, nil
}

func (m *tuiModel) onEvent(e Event) {
	m.state = e.State
	switch e.Kind {
	case "clean":
		m.jobs, m.selID, m.stick = nil, "", true
		m.say("queue cleaned; this is epoch %d", e.State.Epoch)
	case "job":
		found := false
		for i := range m.jobs {
			if m.jobs[i].ID == e.Job.ID {
				if e.Job.Cmd == "" {
					e.Job.Cmd = m.jobs[i].Cmd
				}
				m.jobs[i], found = e.Job, true
				break
			}
		}
		if !found {
			m.jobs = append(m.jobs, e.Job)
		}
		if m.stick {
			if vis := m.visible(); len(vis) > 0 {
				m.selID = vis[len(vis)-1].ID
			}
		}
	}
	m.refreshOutput()
}

func (m *tuiModel) onKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	if key == "ctrl+c" {
		return m, tea.Quit
	}
	switch {
	case m.typing:
		switch key {
		case "enter":
			m.typing = false
			m.input.Blur()
		case "esc":
			m.typing, m.filter = false, ""
			m.input.SetValue("")
			m.input.Blur()
		default:
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			m.filter = m.input.Value()
			m.refreshOutput()
			return m, cmd
		}
		m.refreshOutput()
		return m, nil
	case m.confirm != "":
		what := m.confirm
		m.confirm = ""
		if key != "y" && key != "Y" {
			return m, nil
		}
		if what == "quit" {
			return m, tea.Quit
		}
		m.send(Action{Kind: "clean", Force: true})
		return m, nil
	case m.help:
		m.help = false
		return m, nil
	}

	switch key {
	case "q":
		if n := m.count(statusStarted); n > 0 {
			m.confirm = "quit"
			return m, nil
		}
		return m, tea.Quit
	case "?":
		m.help = true
	case "tab":
		m.tab = (m.tab + 1) % 2
	case "a":
		m.send(Action{Kind: "approve_mode", On: !m.state.Approve})
	case "p":
		m.send(Action{Kind: "pause", On: !m.state.Paused})
	case "C":
		m.confirm = "clean"
	default:
		if m.tab == tabEvents {
			var cmd tea.Cmd
			m.evView, cmd = m.evView.Update(msg)
			return m, cmd
		}
		return m.onJobsKey(key, msg)
	}
	return m, nil
}

func (m *tuiModel) onJobsKey(key string, msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	j, _, ok := m.selected()
	if m.focusOutput {
		switch key {
		case "esc", "enter":
			m.focusOutput = false
		case "f":
			m.follow = !m.follow
			if m.follow {
				m.out.GotoBottom()
			}
		case "g", "home":
			m.out.GotoTop()
			m.follow = false
		case "G", "end":
			m.out.GotoBottom()
			m.follow = true
		default:
			var cmd tea.Cmd
			m.out, cmd = m.out.Update(msg)
			m.follow = m.out.AtBottom()
			return m, cmd
		}
		return m, nil
	}
	switch key {
	case "up", "k":
		m.move(-1)
	case "down", "j":
		m.move(1)
	case "g", "home":
		m.move(-len(m.jobs))
	case "G", "end":
		m.move(len(m.jobs))
	case "pgup":
		m.out.HalfPageUp()
		m.follow = false
	case "pgdown":
		m.out.HalfPageDown()
		m.follow = m.out.AtBottom()
	case "enter":
		m.focusOutput = ok
	case "f":
		m.follow = !m.follow
		if m.follow {
			m.out.GotoBottom()
		}
	case "/":
		m.typing = true
		return m, m.input.Focus()
	case "esc":
		m.filter = ""
		m.input.SetValue("")
	case "c":
		if ok && !isFinal(j.Status) {
			m.send(Action{Kind: "cancel", ID: j.ID})
			m.say("cancelling %s", j.ID)
		}
	case "y", "n":
		// The selected job if it is waiting, else the oldest that is.
		if !ok || j.Status != statusPending {
			ok = false
			for _, p := range m.jobs {
				if p.Status == statusPending {
					j, ok = p, true
					break
				}
			}
		}
		if ok {
			kind := map[string]string{"y": "approve", "n": "reject"}[key]
			m.send(Action{Kind: kind, ID: j.ID})
			m.say("%s: %s", kind, j.ID)
		}
	case "r":
		if ok && j.Kind == "cmd" && j.Cmd != "" {
			id := newID("r")
			if err := (client{m.dir}).submit(Request{ID: id, Cmd: j.Cmd, Bg: j.Bg}); err != nil {
				m.say("not re-run: %v", err)
			} else {
				m.stick = true
				m.say("re-running %s as %s", j.ID, id)
			}
		}
	}
	return m, nil
}

var (
	ansiSeq  = regexp.MustCompile(`\x1b(\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(\x07|\x1b\\)?|[@-Z\\-_])`)
	ctrlChar = regexp.MustCompile(`[\x00-\x08\x0b-\x1f\x7f]`)
)

// plain makes command output safe to place inside the screen.
func plain(s string) string {
	s = ansiSeq.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\t", "    ")
	return ctrlChar.ReplaceAllString(s, "")
}

// readTail returns the last max bytes of a file and whether more came before.
func readTail(path string, max int64) (string, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", false, err
	}
	off := max64(0, fi.Size()-max)
	data, err := io.ReadAll(io.NewSectionReader(f, off, fi.Size()-off))
	return strings.ToValidUTF8(string(data), "�"), off > 0, err
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// refreshOutput loads what the output pane should show, if that changed.
func (m *tuiModel) refreshOutput() {
	if m.width == 0 {
		return
	}
	j, _, ok := m.selected()
	if !ok {
		m.setOutput("none", "Nothing here yet.\n\nA request is one line in "+filepath.ToSlash(filepath.Join(m.dir, inboxName))+", for example:\n\n  {\"id\":\"t1\",\"cmd\":\"echo hello\"}\n\nor, from another terminal:\n\n  pmq run \"echo hello\"")
		return
	}
	logPath := filepath.Join(m.dir, jobsDirName, j.Name+".log")
	size := int64(-1)
	if fi, err := os.Stat(logPath); err == nil {
		size = fi.Size()
	}
	key := fmt.Sprintf("%s|%s|%d", j.ID, j.Status, size)
	if key == m.outKey {
		return
	}
	text := ""
	switch {
	case size > 0:
		tail, cut, _ := readTail(logPath, 256<<10)
		if cut {
			tail = "[earlier output is in " + filepath.ToSlash(logPath) + "]\n" + tail
		}
		text = tail
	case isFinal(j.Status):
		var r Result
		if data, err := os.ReadFile(filepath.Join(m.dir, jobsDirName, j.Name+".json")); err == nil && json.Unmarshal(data, &r) == nil {
			text = r.Output
		}
		if text == "" {
			text = "(no output)"
		}
	case j.Status == statusPending:
		text = "Waiting for your approval.\n\n  y  run it\n  n  reject it"
	case j.Status == statusQueued:
		text = "Waiting in the queue."
	default:
		text = "(no output yet)"
	}
	m.setOutput(key, text)
}

func (m *tuiModel) setOutput(key, text string) {
	changedJob := strings.SplitN(key, "|", 2)[0] != strings.SplitN(m.outKey, "|", 2)[0]
	m.outKey = key
	m.out.SetContent(plain(strings.ReplaceAll(text, "\r\n", "\n")))
	if m.follow || changedJob {
		m.out.GotoBottom()
	}
}

// --- running it ---

// pump passes messages to the program without ever blocking the sender: the
// daemon must not wait for the screen.
type pump struct {
	mu    sync.Mutex
	cond  *sync.Cond
	queue []tea.Msg
}

func newPump(p *tea.Program) *pump {
	q := &pump{}
	q.cond = sync.NewCond(&q.mu)
	go func() {
		for {
			q.mu.Lock()
			for len(q.queue) == 0 {
				q.cond.Wait()
			}
			batch := q.queue
			q.queue = nil
			q.mu.Unlock()
			for _, msg := range batch {
				p.Send(msg)
			}
		}
	}()
	return q
}

func (q *pump) push(msg tea.Msg) {
	q.mu.Lock()
	q.queue = append(q.queue, msg)
	q.mu.Unlock()
	q.cond.Signal()
}

// Write makes the pump a log sink: each line becomes a logMsg.
func (q *pump) Write(p []byte) (int, error) {
	q.push(logMsg(strings.TrimRight(string(p), "\n")))
	return len(p), nil
}

// serveTUI runs the daemon with the TUI in front of it.
func serveTUI(ctx context.Context, cfg Config, actions chan Action) int {
	if err := runTUI(ctx, cfg, actions); err != nil {
		fmt.Fprintln(os.Stderr, "pmq:", err)
		return 1
	}
	return 0
}

// runTUI returns when the user quits, ctx ends or the daemon cannot go on.
func runTUI(ctx context.Context, cfg Config, actions chan Action, opts ...tea.ProgramOption) error {
	m := newTUIModel(cfg.Dir, actions)
	p := tea.NewProgram(m, append([]tea.ProgramOption{tea.WithContext(ctx)}, opts...)...)
	q := newPump(p)

	logger, logFile, err := newLogger(cfg.Dir, newPrettyHandler(q, os.Getenv("NO_COLOR") == ""))
	if err != nil {
		return err
	}
	defer logFile.Close()
	cfg.Log = logger
	cfg.OnEvent = func(e Event) { q.push(eventMsg(e)) }

	dctx, stop := context.WithCancel(ctx)
	defer stop()
	stopped := make(chan error, 1)
	go func() {
		err := Run(dctx, cfg)
		stopped <- err
		q.push(stoppedMsg{err})
	}()

	_, runErr := p.Run()
	stop()
	if err := <-stopped; err != nil {
		logger.Error("daemon_stop", "reason", err.Error())
		return err
	}
	if ctx.Err() != nil {
		return nil // Ctrl-C or SIGTERM: a normal way to stop
	}
	return runErr
}
