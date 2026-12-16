// The terminal UI: the daemon's state, live, with keys to steer it.
//
// It is laid out like lazygit: numbered panels stacked on the left (Status,
// Queue, History, Events), a main view on the right for whatever is selected,
// and one line of keys at the bottom. Keys follow vim where vim has an answer.
//
// The daemon runs in the same process. It reports through Config.OnEvent and
// the logger; the TUI answers through Config.Actions. Output is read from the
// job files, the same ones a caller reads.
//
//   - tui.go       the model and what changes it
//   - tui_keys.go  every key, in one table
//   - tui_cmd.go   the ":" command line
//   - tui_view.go  how it is drawn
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

// The panels, in the order of their number keys.
const (
	panelStatus = iota
	panelQueue
	panelHistory
	panelEvents
	panelCount
)

var panelNames = [panelCount]string{"Status", "Queue", "History", "Events"}

// What the line at the bottom is being used to type.
const (
	modeKeys   = iota // nothing: keys are commands
	modeFilter        // "/" in a list
	modeSearch        // "/" in the main view
	modeCmd           // ":"
	modeMenu          // "/" in the key menu
)

// Zoom levels of the focused view, as in lazygit.
const (
	zoomNormal = iota
	zoomHalf
	zoomFull
)

type rect struct{ x, y, w, h int }

func (r rect) has(x, y int) bool { return x >= r.x && x < r.x+r.w && y >= r.y && y < r.y+r.h }

// popup is a box over the screen: a question, or the key menu.
type popup struct {
	title string
	lines []string       // a question's text
	yes   func() tea.Cmd // run when a question is confirmed
	menu  bool           // the key menu: rows come from the binding table
	cur   int
	query string
}

type tuiModel struct {
	dir     string
	cwd     string
	actions chan<- Action
	started time.Time

	jobs   []JobInfo // in arrival order
	state  DaemonState
	events []string // log lines, oldest first

	panel  int  // the focused panel
	inMain bool // the main view has the focus instead
	zoom   int

	sel    [panelCount]string // selected id in Queue and History
	idx    [panelCount]int    // selected row; for jobs, where to go if sel is gone
	top    [panelCount]int    // first row drawn
	moved  [panelCount]bool   // the user left the default row (newest), so stay put
	rows   [panelCount]int    // rows each panel can show, from the last layout
	rects  [panelCount]rect   // where each panel is, for the mouse
	mainAt rect

	filter string // narrows Queue, History and Events
	search string // highlighted in the main view
	mode   int
	input  textinput.Model

	count   int    // a number typed before a key
	pending string // the start of a key sequence such as "g" or "y"
	popup   *popup

	follow  bool // the main view stays at the end
	out     viewport.Model
	outKey  string // what out currently shows
	outText string
	title   string // of the main view
	sub     string

	width, height int
	note          string
	noteUntil     time.Time
	yanked        string // the last text sent to the clipboard
	err           error  // why the daemon stopped, if it did by itself
}

func newTUIModel(dir string, actions chan<- Action) *tuiModel {
	cwd, _ := os.Getwd()
	out := viewport.New()
	out.SoftWrap = true
	return &tuiModel{dir: dir, cwd: cwd, actions: actions, started: time.Now(), panel: panelQueue, follow: true, input: textinput.New(), out: out}
}

func tick() tea.Cmd {
	return tea.Tick(200*time.Millisecond, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func (m *tuiModel) Init() tea.Cmd { return tick() }

// --- what the panels hold ---

func (m *tuiModel) matches(text string) bool {
	return m.filter == "" || strings.Contains(strings.ToLower(text), strings.ToLower(m.filter))
}

// items returns the requests of a job panel: Queue holds the unfinished ones,
// oldest first; History the finished ones, newest first.
func (m *tuiModel) items(panel int) []JobInfo {
	var out []JobInfo
	for _, j := range m.jobs {
		if isFinal(j.Status) == (panel == panelHistory) && m.matches(j.ID+"\x00"+j.Cmd+"\x00"+j.Status) {
			out = append(out, j)
		}
	}
	if panel == panelHistory {
		for i, k := 0, len(out)-1; i < k; i, k = i+1, k-1 {
			out[i], out[k] = out[k], out[i]
		}
	}
	return out
}

func (m *tuiModel) eventRows() []string {
	if m.filter == "" {
		return m.events
	}
	var out []string
	for _, e := range m.events {
		if m.matches(e) {
			out = append(out, e)
		}
	}
	return out
}

// length is the number of rows in a panel.
func (m *tuiModel) length(panel int) int {
	switch panel {
	case panelQueue, panelHistory:
		return len(m.items(panel))
	case panelEvents:
		return len(m.eventRows())
	}
	return 0
}

// cursor is the selected row of a panel, or -1 if it has none.
func (m *tuiModel) cursor(panel int) int {
	n := m.length(panel)
	if n == 0 {
		return -1
	}
	switch panel {
	case panelQueue, panelHistory:
		for i, j := range m.items(panel) {
			if j.ID == m.sel[panel] {
				return i
			}
		}
		if !m.moved[panel] {
			return 0 // Queue: what runs now. History: the newest.
		}
	case panelEvents:
		if !m.moved[panel] {
			return n - 1 // the newest
		}
	}
	return max(0, min(n-1, m.idx[panel]))
}

func (m *tuiModel) setCursor(panel, i int) {
	n := m.length(panel)
	if n == 0 {
		return
	}
	i = max(0, min(n-1, i))
	m.idx[panel] = i
	switch panel {
	case panelQueue, panelHistory:
		m.sel[panel] = m.items(panel)[i].ID
		m.moved[panel] = i != 0
	case panelEvents:
		m.moved[panel] = i != n-1
	}
	m.follow = true
}

// job returns the request the main view is about. With the Queue focused and
// empty, that is the newest finished one: what a person watching wants to see.
func (m *tuiModel) job() (JobInfo, bool) {
	panel := m.panel
	if panel != panelQueue && panel != panelHistory {
		return JobInfo{}, false
	}
	items := m.items(panel)
	if len(items) == 0 && panel == panelQueue && m.filter == "" {
		panel, items = panelHistory, m.items(panelHistory)
		if len(items) > 0 {
			return items[0], true
		}
	}
	if i := m.cursor(panel); i >= 0 {
		return items[i], true
	}
	return JobInfo{}, false
}

func (m *tuiModel) count1() int { return max(m.count, 1) }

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

func (m *tuiModel) tally(statuses ...string) int {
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

// submit queues a new command, as a client would.
func (m *tuiModel) submit(cmd string, bg bool) {
	id := newID("t")
	if err := (client{m.dir}).submit(Request{ID: id, Cmd: cmd, Bg: bg}); err != nil {
		m.say("not queued: %v", err)
		return
	}
	m.say("queued as %s", id)
}

// --- updates ---

func (m *tuiModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.outKey = ""
	case tickMsg:
		cmd = tick()
	case eventMsg:
		m.onEvent(Event(msg))
	case logMsg:
		m.events = append(m.events, plain(string(msg)))
		if len(m.events) > 1000 {
			m.events = m.events[len(m.events)-1000:]
		}
	case stoppedMsg:
		m.err = msg.err
		return m, tea.Quit
	case tea.KeyPressMsg:
		cmd = m.onKey(msg)
	case tea.MouseClickMsg:
		m.onClick(msg.Mouse())
	case tea.MouseWheelMsg:
		m.onWheel(msg.Mouse())
	}
	m.sync()
	return m, cmd
}

// sync brings everything derived (sizes, scroll positions, the main view) in
// line with the state. It runs after every message.
func (m *tuiModel) sync() {
	if m.width == 0 {
		return
	}
	m.layout()
	for p := 0; p < panelCount; p++ {
		cur, rows := m.cursor(p), max(m.rows[p], 1)
		if cur < 0 {
			m.top[p] = 0
			continue
		}
		m.top[p] = max(0, min(m.top[p], m.length(p)-rows))
		if cur < m.top[p] {
			m.top[p] = cur
		}
		if cur >= m.top[p]+rows {
			m.top[p] = cur - rows + 1
		}
	}
	m.refreshMain()
}

func (m *tuiModel) onEvent(e Event) {
	m.state = e.State
	switch e.Kind {
	case "clean":
		m.jobs = nil
		m.sel, m.idx, m.top, m.moved = [panelCount]string{}, [panelCount]int{}, [panelCount]int{}, [panelCount]bool{}
		m.say("queue cleaned; this is epoch %d", e.State.Epoch)
	case "job":
		for i := range m.jobs {
			if m.jobs[i].ID == e.Job.ID {
				if e.Job.Cmd == "" {
					e.Job.Cmd = m.jobs[i].Cmd
				}
				if isFinal(e.Job.Status) && !isFinal(m.jobs[i].Status) {
					// Finished requests are kept in the order they finished,
					// so History can show the latest one first.
					m.jobs = append(append(m.jobs[:i:i], m.jobs[i+1:]...), e.Job)
					return
				}
				m.jobs[i] = e.Job
				return
			}
		}
		m.jobs = append(m.jobs, e.Job)
	}
}

// focus moves the focus to a panel.
func (m *tuiModel) focus(panel int) {
	m.panel = (panel + panelCount) % panelCount
	m.inMain = false
	m.follow = true
}

func (m *tuiModel) onClick(ms tea.Mouse) {
	if ms.Button != tea.MouseLeft || m.popup != nil {
		return
	}
	if m.mainAt.has(ms.X, ms.Y) {
		m.inMain = true
		return
	}
	for p, r := range m.rects {
		if r.has(ms.X, ms.Y) {
			m.focus(p)
			if row := ms.Y - r.y - 1; row >= 0 && row < m.rows[p] {
				m.setCursor(p, m.top[p]+row)
			}
			return
		}
	}
}

func (m *tuiModel) onWheel(ms tea.Mouse) {
	delta := 3
	if ms.Button == tea.MouseWheelUp {
		delta = -3
	} else if ms.Button != tea.MouseWheelDown {
		return
	}
	if m.popup != nil {
		m.popup.cur += delta / 3
		return
	}
	for p, r := range m.rects {
		if r.has(ms.X, ms.Y) {
			m.setCursor(p, m.cursor(p)+delta/3)
			return
		}
	}
	m.scrollMain(delta)
}

// scrollMain moves the main view by lines.
func (m *tuiModel) scrollMain(lines int) {
	if lines < 0 {
		m.out.ScrollUp(-lines)
	} else {
		m.out.ScrollDown(lines)
	}
	m.follow = m.out.AtBottom()
}

// --- the main view ---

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
	off := fi.Size() - max
	if off < 0 {
		off = 0
	}
	data, err := io.ReadAll(io.NewSectionReader(f, off, fi.Size()-off))
	return strings.ToValidUTF8(string(data), "\uFFFD"), off > 0, err
}

// jobOutput returns the text to show for a request and a key that changes
// whenever that text may have.
func (m *tuiModel) jobOutput(j JobInfo) (key, text string) {
	logPath := filepath.Join(m.dir, jobsDirName, j.Name+".log")
	size := int64(-1)
	if fi, err := os.Stat(logPath); err == nil {
		size = fi.Size()
	}
	key = fmt.Sprintf("job|%s|%s|%d", j.ID, j.Status, size)
	if key == m.outKey {
		return key, m.outText
	}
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
		text = "Waiting for your approval.\n\n  space  run it\n  d      reject it"
	case j.Status == statusQueued:
		text = "Waiting in the queue."
	default:
		text = "(no output yet)"
	}
	return key, text
}

const emptyHelp = `Nothing here yet.

A request is one line in the inbox, for example:

  {"id":"t1","cmd":"echo hello"}

From another terminal:   pmq run "echo hello"
From here:               :run echo hello`

// statusText describes the daemon for the Status panel's main view.
func (m *tuiModel) statusText() string {
	var b strings.Builder
	row := func(k, v string) { fmt.Fprintf(&b, "%-10s %s\n", k, v) }
	row("folder", filepath.ToSlash(m.dir))
	row("cwd", m.cwd)
	if s, ok := readStatus(m.dir); ok {
		row("daemon", fmt.Sprintf("%s, pid %d, pmq %s", s.State, s.PID, s.Version))
		row("host", s.OS+"/"+s.Arch)
		row("shell", strings.TrimSpace(s.Shell+" "+s.ShellVersion))
		row("timeout", s.DefaultTimeout)
		row("output", fmt.Sprintf("%d bytes per result, at most %d on request", s.MaxOutput, s.MaxOutputLimit))
		row("background", fmt.Sprintf("%d at once", s.BgJobs))
	}
	onOff := map[bool]string{true: "on", false: "off"}
	row("epoch", fmt.Sprint(m.state.Epoch))
	row("approval", onOff[m.state.Approve]+"   (a switches it)")
	row("paused", onOff[m.state.Paused]+"   (p switches it)")
	row("requests", fmt.Sprintf("%d running, %d pending, %d queued, %d finished",
		m.tally(statusStarted), m.tally(statusPending), m.tally(statusQueued), len(m.items(panelHistory))))
	b.WriteString("\nPress ? for the keys, : for the command line.")
	return b.String()
}

// refreshMain loads what the main view should show, if that changed.
func (m *tuiModel) refreshMain() {
	var key, text string
	m.title, m.sub = "", ""
	switch j, ok := m.job(); {
	case ok:
		key, text = m.jobOutput(j)
		m.title = jobTitle(j)
		m.sub = "$ " + strings.Join(strings.Fields(j.Cmd), " ")
	case m.panel == panelStatus:
		text = m.statusText()
		key = "status|" + text
		m.title, m.sub = "pmq", "uptime "+uptime(time.Since(m.started))
	case m.panel == panelEvents:
		rows := m.eventRows()
		if i := m.cursor(panelEvents); i >= 0 {
			text = rows[i]
			m.sub = fmt.Sprintf("event %d of %d", i+1, len(rows))
		} else {
			text = "No events."
		}
		key = "event|" + text
		m.title = "Event"
	default:
		key, text = "empty|"+m.filter, emptyHelp
		if m.filter != "" {
			text = "Nothing matches the filter."
		}
		m.title = panelNames[m.panel]
	}
	if key == m.outKey {
		return
	}
	// Only the output of one request is worth following to its end.
	sameThing := strings.HasPrefix(key, "job|") && strings.SplitN(key, "|", 3)[1] == strings.SplitN(m.outKey+"||", "|", 3)[1]
	m.outKey, m.outText = key, text
	m.out.SetContent(plain(strings.ReplaceAll(text, "\r\n", "\n")))
	m.highlight()
	switch {
	case !strings.HasPrefix(key, "job|"):
		m.out.GotoTop()
	case m.follow || !sameThing:
		m.out.GotoBottom()
	}
}

// highlight marks the search matches in the main view.
func (m *tuiModel) highlight() int {
	m.out.ClearHighlights()
	if m.search == "" {
		return 0
	}
	pattern := regexp.QuoteMeta(m.search)
	if m.search == strings.ToLower(m.search) {
		pattern = "(?i)" + pattern // like vim's smartcase
	}
	found := regexp.MustCompile(pattern).FindAllStringIndex(m.out.GetContent(), -1)
	m.out.SetHighlights(found)
	return len(found)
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
