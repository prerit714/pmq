// Every key of the TUI, in one table. Key handling, the line of keys at the
// bottom and the "?" menu are all read from it, so they cannot disagree.
package main

import (
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
)

// Where a key applies.
const (
	ctxStatus = 1 << iota
	ctxQueue
	ctxHistory
	ctxEvents
	ctxMain

	ctxJobs  = ctxQueue | ctxHistory
	ctxLists = ctxJobs | ctxEvents
	ctxSide  = ctxLists | ctxStatus
	ctxAll   = ctxSide | ctxMain
)

func (m *tuiModel) ctx() int {
	if m.inMain {
		return ctxMain
	}
	return 1 << m.panel
}

// binding is one key, or one line of the key menu.
type binding struct {
	keys  []string // as Bubble Tea names them; empty for a line that only explains
	seq   bool     // keys are sequences of single keys, such as "gg"
	label string   // how the key is shown
	desc  string
	ctx   int
	bar   bool                    // shown in the line at the bottom
	short string                  // what the bottom line calls it, if desc is too long
	last  bool                    // kept at the right end of the bottom line
	ok    func(*tuiModel) bool    // nil: always
	run   func(*tuiModel) tea.Cmd // nil: nothing to run
}

func (b binding) applies(m *tuiModel) bool {
	return b.ctx&m.ctx() != 0 && (b.ok == nil || b.ok(m))
}

// Conditions on the selected request.
func hasJob(m *tuiModel) bool { _, ok := m.job(); return ok }
func isPending(m *tuiModel) bool {
	j, ok := m.job()
	return ok && j.Status == statusPending
}
func isLive(m *tuiModel) bool {
	j, ok := m.job()
	return ok && !isFinal(j.Status) && j.Status != statusPending
}
func isCommand(m *tuiModel) bool {
	j, ok := m.job()
	return ok && j.Kind == "cmd" && j.Cmd != ""
}
func hasSearch(m *tuiModel) bool { return m.search != "" }

// do wraps a function that returns nothing.
func do(f func(*tuiModel)) func(*tuiModel) tea.Cmd {
	return func(m *tuiModel) tea.Cmd { f(m); return nil }
}

var bindings []binding

func init() {
	bindings = []binding{
		// What can be done to the selected request comes first: these are the
		// keys the bottom line has room for.
		{keys: []string{"space"}, label: "space", desc: "approve", ctx: ctxJobs | ctxMain, bar: true, ok: isPending, run: do(func(m *tuiModel) {
			j, _ := m.job()
			m.send(Action{Kind: "approve", ID: j.ID})
			m.say("approved %s", j.ID)
		})},
		{keys: []string{"d"}, label: "d", desc: "reject", ctx: ctxJobs | ctxMain, bar: true, ok: isPending, run: do(func(m *tuiModel) {
			j, _ := m.job()
			m.ask("Reject", []string{j.ID, "$ " + j.Cmd, "", "It will not run."}, func() tea.Cmd {
				m.send(Action{Kind: "reject", ID: j.ID})
				m.say("rejected %s", j.ID)
				return nil
			})
		})},
		{keys: []string{"d"}, label: "d", desc: "cancel", ctx: ctxJobs | ctxMain, bar: true, ok: isLive, run: do(func(m *tuiModel) {
			j, _ := m.job()
			m.ask("Cancel", []string{j.ID, "$ " + j.Cmd, "", "Its whole process tree is killed."}, func() tea.Cmd {
				m.send(Action{Kind: "cancel", ID: j.ID})
				m.say("cancelling %s", j.ID)
				return nil
			})
		})},
		{keys: []string{"r"}, label: "r", desc: "run again", ctx: ctxJobs | ctxMain, bar: true, ok: isCommand, run: do(func(m *tuiModel) {
			j, _ := m.job()
			m.submit(j.Cmd, j.Bg)
		})},
		{label: "y", desc: "yank", ctx: ctxJobs | ctxMain, bar: true, ok: hasJob},
		{keys: []string{"yy"}, seq: true, label: "yy", desc: "copy the command", ctx: ctxJobs | ctxMain, ok: hasJob, run: func(m *tuiModel) tea.Cmd {
			j, _ := m.job()
			return m.yank("command", j.Cmd)
		}},
		{keys: []string{"yi"}, seq: true, label: "yi", desc: "copy the id", ctx: ctxJobs | ctxMain, ok: hasJob, run: func(m *tuiModel) tea.Cmd {
			j, _ := m.job()
			return m.yank("id", j.ID)
		}},
		{keys: []string{"yo"}, seq: true, label: "yo", desc: "copy the output", ctx: ctxJobs | ctxMain, ok: hasJob, run: func(m *tuiModel) tea.Cmd {
			return m.yank("output", m.out.GetContent())
		}},

		// Moving between views.
		{keys: []string{"enter"}, label: "enter", desc: "focus the main view", short: "view", ctx: ctxSide, bar: true, run: do(func(m *tuiModel) { m.inMain = true })},
		{keys: []string{"esc"}, label: "esc", desc: "back", ctx: ctxMain, bar: true, run: do(func(m *tuiModel) { m.inMain = false })},
		{keys: []string{"esc"}, label: "esc", desc: "clear the filter, the search and the zoom", ctx: ctxSide, run: do(func(m *tuiModel) {
			switch {
			case m.filter != "":
				m.filter = ""
			case m.search != "":
				m.search = ""
				m.highlight()
			default:
				m.zoom = zoomNormal
			}
		})},
		{label: "1-4", desc: "jump to a panel", short: "panel", ctx: ctxAll, bar: true},
		{keys: []string{"l", "right", "tab"}, label: "l →", desc: "next panel", ctx: ctxAll, run: do(func(m *tuiModel) { m.focus(m.panel + 1) })},
		{keys: []string{"h", "left", "shift+tab"}, label: "h ←", desc: "previous panel", ctx: ctxSide, run: do(func(m *tuiModel) { m.focus(m.panel - 1) })},
		{keys: []string{"h", "left", "shift+tab"}, label: "h ←", desc: "back to the panel", ctx: ctxMain, run: do(func(m *tuiModel) { m.inMain = false })},

		// Moving inside a view.
		{keys: []string{"j", "down"}, label: "j ↓", desc: "down", ctx: ctxAll, run: do(func(m *tuiModel) { m.step(m.count1()) })},
		{keys: []string{"k", "up"}, label: "k ↑", desc: "up", ctx: ctxAll, run: do(func(m *tuiModel) { m.step(-m.count1()) })},
		{keys: []string{"gg", "<", "home"}, seq: true, label: "gg <", desc: "first", ctx: ctxAll, run: do(func(m *tuiModel) { m.jump(max(m.count, 1)) })},
		{keys: []string{"G", ">", "end"}, label: "G >", desc: "last, or the row of the number before it", ctx: ctxAll, run: do(func(m *tuiModel) {
			if m.count > 0 {
				m.jump(m.count)
			} else {
				m.jump(1 << 30)
			}
		})},
		{keys: []string{"ctrl+d"}, label: "ctrl+d", desc: "main view: half a page down", ctx: ctxAll, run: do(func(m *tuiModel) { m.scrollMain(m.count1() * max(m.out.Height()/2, 1)) })},
		{keys: []string{"ctrl+u"}, label: "ctrl+u", desc: "main view: half a page up", ctx: ctxAll, run: do(func(m *tuiModel) { m.scrollMain(-m.count1() * max(m.out.Height()/2, 1)) })},
		{keys: []string{"ctrl+f", "pgdown"}, label: "ctrl+f", desc: "a page down", ctx: ctxAll, run: do(func(m *tuiModel) { m.page(m.count1()) })},
		{keys: []string{"ctrl+b", "pgup"}, label: "ctrl+b", desc: "a page up", ctx: ctxAll, run: do(func(m *tuiModel) { m.page(-m.count1()) })},
		{keys: []string{"H"}, label: "H", desc: "top of what is shown", ctx: ctxLists, run: do(func(m *tuiModel) { m.setCursor(m.panel, m.top[m.panel]) })},
		{keys: []string{"M"}, label: "M", desc: "middle of what is shown", ctx: ctxLists, run: do(func(m *tuiModel) {
			shown := min(m.rows[m.panel], m.length(m.panel)-m.top[m.panel])
			m.setCursor(m.panel, m.top[m.panel]+(shown-1)/2)
		})},
		{keys: []string{"L"}, label: "L", desc: "bottom of what is shown", ctx: ctxLists, run: do(func(m *tuiModel) { m.setCursor(m.panel, m.top[m.panel]+m.rows[m.panel]-1) })},
		{label: "5j 50G", desc: "a number first repeats a motion; it starts with 5-9", ctx: ctxAll},

		// Finding things.
		{keys: []string{"/"}, label: "/", desc: "filter", ctx: ctxLists, bar: true, run: func(m *tuiModel) tea.Cmd { return m.type_(modeFilter, "/", m.filter) }},
		{keys: []string{"/"}, label: "/", desc: "search the text", short: "search", ctx: ctxMain | ctxStatus, bar: true, run: func(m *tuiModel) tea.Cmd {
			m.inMain = true
			return m.type_(modeSearch, "/", "")
		}},
		{keys: []string{"n"}, label: "n", desc: "next match", ctx: ctxAll, ok: hasSearch, run: do(func(m *tuiModel) { m.out.HighlightNext(); m.follow = false })},
		{keys: []string{"N"}, label: "N", desc: "previous match", ctx: ctxAll, ok: hasSearch, run: do(func(m *tuiModel) { m.out.HighlightPrevious(); m.follow = false })},
		{keys: []string{"f"}, label: "f", desc: "follow the end of the output", ctx: ctxAll, run: do(func(m *tuiModel) {
			m.follow = !m.follow
			if m.follow {
				m.out.GotoBottom()
			}
		})},

		// The daemon.
		{keys: []string{"a"}, label: "a", desc: "approval mode on or off", ctx: ctxAll, run: do(func(m *tuiModel) { m.send(Action{Kind: "approve_mode", On: !m.state.Approve}) })},
		{keys: []string{"p"}, label: "p", desc: "pause or resume the queue", ctx: ctxAll, run: do(func(m *tuiModel) { m.send(Action{Kind: "pause", On: !m.state.Paused}) })},
		{keys: []string{"C"}, label: "C", desc: "clean: archive everything and start fresh", ctx: ctxAll, run: do(func(m *tuiModel) {
			lines := []string{"Archive every request and result", "and start with an empty queue?"}
			if busy := m.tally(statusStarted, statusQueued, statusPending); busy > 0 {
				lines = append(lines, "", plural(busy, "unfinished request")+" will be cancelled first.")
			}
			m.ask("Clean", lines, func() tea.Cmd {
				m.send(Action{Kind: "clean", Force: true})
				return nil
			})
		})},

		// The window.
		{keys: []string{"+"}, label: "+", desc: "zoom the focused view: normal, half, full", ctx: ctxAll, run: do(func(m *tuiModel) { m.zoom = (m.zoom + 1) % 3 })},
		{keys: []string{"_"}, label: "_", desc: "zoom back", ctx: ctxAll, run: do(func(m *tuiModel) { m.zoom = (m.zoom + 2) % 3 })},
		{keys: []string{":"}, label: ":", desc: "command line", short: "command", ctx: ctxAll, bar: true, run: func(m *tuiModel) tea.Cmd { return m.type_(modeCmd, ":", "") }},
		{keys: []string{"?"}, label: "?", desc: "keys", ctx: ctxAll, bar: true, last: true, run: do(func(m *tuiModel) { m.popup = &popup{title: "Keys", menu: true} })},
		{keys: []string{"q"}, label: "q", desc: "quit", ctx: ctxAll, bar: true, last: true, run: func(m *tuiModel) tea.Cmd { return m.quit(false) }},
	}
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	if strings.HasSuffix(what, "ch") {
		return strconv.Itoa(n) + " " + what + "es"
	}
	return strconv.Itoa(n) + " " + what + "s"
}

// --- what the keys do ---

// step moves down by n rows (up if negative): the selection in a panel, the
// text in the main view.
func (m *tuiModel) step(n int) {
	if m.inMain || m.panel == panelStatus {
		m.scrollMain(n)
		return
	}
	m.setCursor(m.panel, m.cursor(m.panel)+n)
}

// jump goes to a row, counted from 1. A row past the end is the last one.
func (m *tuiModel) jump(row int) {
	if m.inMain || m.panel == panelStatus {
		if row <= 1 {
			m.out.GotoTop()
			m.follow = false
		} else {
			m.out.GotoBottom()
			m.follow = true
		}
		return
	}
	m.setCursor(m.panel, row-1)
}

func (m *tuiModel) page(n int) {
	if m.inMain || m.panel == panelStatus {
		m.scrollMain(n * max(m.out.Height(), 1))
		return
	}
	m.setCursor(m.panel, m.cursor(m.panel)+n*max(m.rows[m.panel], 1))
}

// yank sends text to the terminal's clipboard. Whether it arrives depends on
// the terminal (OSC 52), so the note does not claim more than that.
func (m *tuiModel) yank(what, text string) tea.Cmd {
	m.yanked = text
	m.say("sent the %s to the terminal's clipboard", what)
	return tea.SetClipboard(text)
}

func (m *tuiModel) ask(title string, lines []string, yes func() tea.Cmd) {
	m.popup = &popup{title: title, lines: lines, yes: yes}
}

// quit ends the program, after asking if commands would be interrupted.
func (m *tuiModel) quit(force bool) tea.Cmd {
	n := m.tally(statusStarted)
	if n == 0 || force {
		return tea.Quit
	}
	m.ask("Quit", []string{plural(n, "command") + " still running.", "Quitting interrupts them."}, func() tea.Cmd { return tea.Quit })
	return nil
}

// type_ starts typing on the bottom line.
func (m *tuiModel) type_(mode int, prompt, text string) tea.Cmd {
	m.mode = mode
	m.input.Prompt = prompt
	m.input.SetValue(text)
	m.input.CursorEnd()
	return m.input.Focus()
}

// menuRows are the lines of the key menu: every key that applies here.
func (m *tuiModel) menuRows() []binding {
	var rows []binding
	query := ""
	if m.popup != nil {
		query = strings.ToLower(m.popup.query)
	}
	// The menu covers the screen, so "here" is what was focused before it.
	for _, b := range bindings {
		if b.applies(m) && !(b.label == "y" && b.run == nil) && strings.Contains(strings.ToLower(b.label+" "+b.desc), query) {
			rows = append(rows, b)
		}
	}
	return rows
}

// barKeys are the keys worth showing on the bottom line right now.
func (m *tuiModel) barKeys() []binding {
	var out []binding
	for _, b := range bindings {
		if b.bar && b.applies(m) {
			out = append(out, b)
		}
	}
	return out
}

// --- key handling ---

func (m *tuiModel) onKey(msg tea.KeyPressMsg) tea.Cmd {
	key := msg.String()
	switch {
	case key == "ctrl+c":
		return tea.Quit
	case m.mode != modeKeys:
		return m.onTyping(key, msg)
	case m.popup != nil:
		return m.onPopup(key)
	}

	// Numbers are both lazygit's panel keys and vim's counts. The rule has no
	// timing in it: 1-4 pressed first is a panel; a number that starts with
	// 5-9 is a count for the next motion. ":N" goes to any row.
	if len(key) == 1 && key[0] >= '0' && key[0] <= '9' && m.pending == "" {
		d := int(key[0] - '0')
		switch {
		case m.count > 0:
			m.count = min(m.count*10+d, 99999)
		case d >= 1 && d <= panelCount:
			m.focus(d - 1)
		case d >= 5:
			m.count = d
		}
		return nil
	}

	seq := m.pending + key
	more := false
	for _, b := range bindings {
		if b.run == nil || !b.applies(m) {
			continue
		}
		for _, k := range b.keys {
			if k == seq {
				cmd := b.run(m)
				m.count, m.pending = 0, ""
				return cmd
			}
			if b.seq && len(k) > len(seq) && strings.HasPrefix(k, seq) {
				more = true
			}
		}
	}
	if more {
		m.pending = seq
		return nil
	}
	m.count, m.pending = 0, ""
	return nil
}

// onTyping handles keys while the bottom line is an input.
func (m *tuiModel) onTyping(key string, msg tea.KeyPressMsg) tea.Cmd {
	mode, text := m.mode, m.input.Value()
	stop := func() {
		m.mode = modeKeys
		m.input.Blur()
	}
	switch {
	case key == "enter":
		stop()
		switch mode {
		case modeSearch:
			m.search = text
			if n := m.highlight(); text != "" && n == 0 {
				m.say("not found: %s", text)
			} else if n > 0 {
				m.out.HighlightNext()
				m.follow = false
				m.say("%s; n and N move between them", plural(n, "match"))
			}
		case modeCmd:
			return m.command(text)
		}
		return nil
	case key == "esc", key == "backspace" && text == "":
		stop()
		switch mode {
		case modeFilter:
			m.filter = ""
		case modeMenu:
			m.popup.query = ""
		}
		return nil
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	switch mode {
	case modeFilter:
		m.filter = m.input.Value()
	case modeMenu:
		m.popup.query, m.popup.cur = m.input.Value(), 0
	}
	return cmd
}

// onPopup handles keys while a popup is open.
func (m *tuiModel) onPopup(key string) tea.Cmd {
	p := m.popup
	if !p.menu {
		switch key {
		case "enter", "y":
			m.popup = nil
			return p.yes()
		case "esc", "n", "q":
			m.popup = nil
		}
		return nil
	}
	rows := m.menuRows()
	switch key {
	case "esc", "q", "?":
		m.popup = nil
	case "j", "down":
		p.cur++
	case "k", "up":
		p.cur--
	case "g", "home":
		p.cur = 0
	case "G", "end":
		p.cur = len(rows) - 1
	case "/":
		return m.type_(modeMenu, "/", p.query)
	case "enter":
		m.popup = nil
		if p.cur >= 0 && p.cur < len(rows) && rows[p.cur].run != nil {
			return rows[p.cur].run(m)
		}
	}
	p.cur = max(0, min(len(rows)-1, p.cur))
	return nil
}
