// How the TUI is drawn.
package main

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// Colours are the terminal's own 16, so the TUI follows its theme.
var (
	colGreen  = lipgloss.Color("2")
	colRed    = lipgloss.Color("1")
	colYellow = lipgloss.Color("3")
	colBlue   = lipgloss.Color("4")
	colCyan   = lipgloss.Color("6")
	colGrey   = lipgloss.Color("8")

	styleTitle  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("0")).Background(colCyan).Padding(0, 1)
	styleDim    = lipgloss.NewStyle().Foreground(colGrey)
	styleBold   = lipgloss.NewStyle().Bold(true)
	styleWarn   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("0")).Background(colYellow).Padding(0, 1)
	styleSel    = lipgloss.NewStyle().Reverse(true)
	styleBox    = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(colGrey)
	styleBoxOn  = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(colCyan)
	styleKey    = lipgloss.NewStyle().Foreground(colCyan)
	styleTabOn  = lipgloss.NewStyle().Bold(true).Underline(true)
	styleNotice = lipgloss.NewStyle().Foreground(colYellow)
)

func statusStyle(status string) lipgloss.Style {
	switch status {
	case statusDone:
		return lipgloss.NewStyle().Foreground(colGreen)
	case statusFailed, statusRejected:
		return lipgloss.NewStyle().Foreground(colRed)
	case statusTimeout, statusCancelled, statusInterrupted, statusPending:
		return lipgloss.NewStyle().Foreground(colYellow)
	case statusStarted:
		return lipgloss.NewStyle().Foreground(colBlue)
	}
	return styleDim
}

func statusIcon(status string) string {
	switch status {
	case statusDone:
		return "✓"
	case statusFailed:
		return "✗"
	case statusTimeout:
		return "◷"
	case statusCancelled, statusRejected:
		return "⊘"
	case statusInterrupted:
		return "!"
	case statusStarted:
		return "▶"
	case statusPending:
		return "?"
	}
	return "·"
}

// short formats a duration for a narrow column.
func short(d time.Duration) string {
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}

func jobDuration(j JobInfo) string {
	switch {
	case j.Status == statusStarted && !j.Start.IsZero():
		return short(time.Since(j.Start))
	case isFinal(j.Status) && (j.DurationMS > 0 || j.Kind == "cmd"):
		return short(time.Duration(j.DurationMS) * time.Millisecond)
	}
	return ""
}

// fit makes s exactly w cells wide: cut with an ellipsis or padded.
func fit(s string, w int) string {
	if w <= 0 {
		return ""
	}
	s = ansi.Truncate(s, w, "…")
	if pad := w - lipgloss.Width(s); pad > 0 {
		s += strings.Repeat(" ", pad)
	}
	return s
}

// Sizes of the two panes, borders included.
func (m *tuiModel) panes() (leftW, rightW, bodyH int) {
	bodyH = max(m.height-3, 3) // header, note line, key line
	leftW = max(min(m.width*2/5, 64), 24)
	leftW = min(leftW, max(m.width-20, 0))
	return leftW, m.width - leftW, bodyH
}

// layout sizes the scrolling views to the window.
func (m *tuiModel) layout() {
	_, rightW, bodyH := m.panes()
	m.out.SetWidth(max(rightW-2, 1))
	m.out.SetHeight(max(bodyH-2-2, 1)) // borders, then title and command lines
	m.evView.SetWidth(max(m.width-2, 1))
	m.evView.SetHeight(max(bodyH-2, 1))
	m.input.SetWidth(20)
}

func (m *tuiModel) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	v.WindowTitle = "pmq"
	return v
}

func (m *tuiModel) render() string {
	if m.width < 30 || m.height < 8 {
		return "pmq: the window is too small"
	}
	_, _, bodyH := m.panes()
	var body string
	switch {
	case m.help:
		body = m.renderHelp(bodyH)
	case m.tab == tabEvents:
		body = styleBoxOn.Width(m.width).Height(bodyH).Render(m.evView.View())
	default:
		body = m.renderJobs()
	}
	return strings.Join([]string{m.renderHeader(), body, m.renderNote(), m.renderKeys()}, "\n")
}

func (m *tuiModel) renderHeader() string {
	parts := []string{styleTitle.Render("pmq")}
	if m.state.Approve {
		parts = append(parts, styleWarn.Render("APPROVE"))
	}
	if m.state.Paused {
		parts = append(parts, styleWarn.Render("PAUSED"))
	}
	count := func(label string, style lipgloss.Style, statuses ...string) {
		if n := m.count(statuses...); n > 0 {
			parts = append(parts, style.Render(fmt.Sprintf("%d %s", n, label)))
		}
	}
	count("running", statusStyle(statusStarted), statusStarted)
	count("pending", statusStyle(statusPending), statusPending)
	count("queued", styleDim, statusQueued)
	count("done", statusStyle(statusDone), statusDone)
	count("failed", statusStyle(statusFailed), statusFailed, statusTimeout, statusRejected)
	count("stopped", statusStyle(statusCancelled), statusCancelled, statusInterrupted)

	tabs := []string{"jobs", "events"}
	tabs[m.tab] = styleTabOn.Render(tabs[m.tab])
	up := short(time.Since(m.started))
	if d := time.Since(m.started); d < time.Minute {
		up = fmt.Sprintf("%ds", int(d.Seconds()))
	}
	right := styleDim.Render("  up "+up+"  ") + tabs[0] + styleDim.Render(" | ") + tabs[1] + " "
	left := strings.Join(parts, "  ") + "  " + styleDim.Render(m.cwd)
	return fit(left, m.width-lipgloss.Width(right)) + right
}

func (m *tuiModel) renderJobs() string {
	leftW, rightW, bodyH := m.panes()
	innerW, innerH := leftW-2, bodyH-2

	// The list, scrolled so the selection is in view.
	vis := m.visible()
	sel, selIdx, ok := m.selected()
	first := 0
	if selIdx >= innerH {
		first = selIdx - innerH + 1
	}
	idW := min(18, max(innerW/3, 6))
	var rows []string
	for i := first; i < len(vis) && len(rows) < innerH; i++ {
		j := vis[i]
		dur := jobDuration(j)
		cmd := strings.Join(strings.Fields(j.Cmd), " ")
		if j.Bg {
			cmd = "[bg] " + cmd
		}
		cmdW := innerW - 2 - idW - 1 - 8
		icon := statusIcon(j.Status)
		line := fit(icon+" "+fit(j.ID, idW)+" "+fit(cmd, cmdW)+fmt.Sprintf("%8s", dur), innerW)
		if i == selIdx {
			line = styleSel.Render(line)
		} else {
			line = statusStyle(j.Status).Render(icon) + line[len(icon):]
		}
		rows = append(rows, line)
	}
	if len(vis) == 0 {
		empty := "no requests yet"
		if m.filter != "" {
			empty = "nothing matches the filter"
		}
		rows = append(rows, styleDim.Render(empty))
	}
	leftStyle, rightStyle := styleBoxOn, styleBox
	if m.focusOutput {
		leftStyle, rightStyle = styleBox, styleBoxOn
	}
	left := leftStyle.Width(leftW).Height(bodyH).Render(strings.Join(rows, "\n"))

	// The selected job and its output.
	rw := rightW - 2
	title, cmdLine := styleDim.Render("no request selected"), ""
	if ok {
		bits := []string{styleBold.Render(sel.ID), statusStyle(sel.Status).Render(sel.Status)}
		if isFinal(sel.Status) && sel.Kind == "cmd" && sel.Status != statusDone {
			bits = append(bits, fmt.Sprintf("exit %d", sel.Exit))
		}
		if d := jobDuration(sel); d != "" {
			bits = append(bits, d)
		}
		if sel.Bg {
			bits = append(bits, "background")
		}
		if !m.follow {
			bits = append(bits, styleNotice.Render("scrolled (f to follow)"))
		}
		title = strings.Join(bits, styleDim.Render(" · "))
		cmdLine = styleDim.Render("$ " + strings.Join(strings.Fields(sel.Cmd), " "))
	}
	right := rightStyle.Width(rightW).Height(bodyH).Render(fit(title, rw) + "\n" + fit(cmdLine, rw) + "\n" + m.out.View())
	return lipgloss.JoinHorizontal(lipgloss.Top, left, right)
}

func (m *tuiModel) renderNote() string {
	switch {
	case m.help:
		return fit(styleNotice.Render("press any key to close the help"), m.width)
	case m.confirm == "quit":
		return fit(styleWarn.Render(fmt.Sprintf("%d running; they will be interrupted. Quit? y/n", m.count(statusStarted))), m.width)
	case m.confirm == "clean":
		busy := m.count(statusStarted, statusQueued, statusPending)
		text := "Archive the queue and start fresh? y/n"
		if busy > 0 {
			text = fmt.Sprintf("Cancel %d unfinished and archive the queue? y/n", busy)
		}
		return fit(styleWarn.Render(text), m.width)
	case m.typing:
		return fit(m.input.View(), m.width)
	case m.note != "" && time.Now().Before(m.noteUntil):
		return fit(styleNotice.Render(m.note), m.width)
	case m.filter != "":
		return fit(styleDim.Render("filter: ")+m.filter+styleDim.Render("  (esc clears)"), m.width)
	case m.count(statusPending) > 0:
		return fit(styleNotice.Render(fmt.Sprintf("%d waiting for approval: y runs, n rejects", m.count(statusPending))), m.width)
	}
	return fit("", m.width)
}

func (m *tuiModel) renderKeys() string {
	keys := [][2]string{{"↑↓", "select"}, {"enter", "output"}, {"c", "cancel"}, {"r", "re-run"}, {"/", "filter"}, {"a", "approval"}, {"p", "pause"}, {"C", "clean"}, {"tab", "events"}, {"?", "help"}, {"q", "quit"}}
	if m.focusOutput {
		keys = [][2]string{{"↑↓ pgup pgdn", "scroll"}, {"g/G", "top/end"}, {"f", "follow"}, {"esc", "back"}, {"?", "help"}, {"q", "quit"}}
	}
	var parts []string
	for _, k := range keys {
		parts = append(parts, styleKey.Render(k[0])+" "+styleDim.Render(k[1]))
	}
	return fit(strings.Join(parts, "  "), m.width)
}

const helpText = `Requests
  ↑ ↓  j k      select a request         g G   first, last
  enter         read its output          esc   back to the list
  c             cancel it (running or waiting)
  r             run its command again, under a new id
  /             filter by id, command or status
Output
  pgup pgdn     scroll                   f     follow the end again
Approval
  a             switch approval mode on or off
  y  n          run or reject the request that is waiting
Queue
  p             pause: start nothing new until pressed again
  C             clean: archive everything and start fresh
Other
  tab           events (the daemon's log)
  q  ctrl+c     quit; commands still running are interrupted`

func (m *tuiModel) renderHelp(h int) string {
	lines := strings.Split(helpText, "\n")
	if len(lines) > h-2 {
		lines = lines[:h-2]
	}
	for i := range lines {
		lines[i] = fit(lines[i], m.width-4)
	}
	return styleBoxOn.Width(m.width).Height(h).Padding(0, 1).Render(strings.Join(lines, "\n"))
}
