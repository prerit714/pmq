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

	styleDim    = lipgloss.NewStyle().Foreground(colGrey)
	styleBold   = lipgloss.NewStyle().Bold(true)
	styleWarn   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("0")).Background(colYellow).Padding(0, 1)
	styleSel    = lipgloss.NewStyle().Reverse(true)
	styleEdge   = lipgloss.NewStyle().Foreground(colGrey)
	styleEdgeOn = lipgloss.NewStyle().Foreground(colCyan).Bold(true)
	styleKey    = lipgloss.NewStyle().Foreground(colCyan)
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

func uptime(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return short(d)
}

// jobTitle is the heading of the main view for a request.
func jobTitle(j JobInfo) string {
	bits := []string{styleBold.Render(j.ID), statusStyle(j.Status).Render(j.Status)}
	if isFinal(j.Status) && j.Kind == "cmd" && j.Status != statusDone {
		bits = append(bits, fmt.Sprintf("exit %d", j.Exit))
	}
	if d := jobDuration(j); d != "" {
		bits = append(bits, d)
	}
	if j.Bg {
		bits = append(bits, "background")
	}
	return strings.Join(bits, styleDim.Render(" · "))
}

// --- layout ---

const (
	minWidth  = 30
	minHeight = 10 // nine rows of panels and the bottom line
)

// layout decides where everything goes: the side panels, the main view, and
// how many rows each can show. Views that are not drawn get an empty rect.
func (m *tuiModel) layout() {
	W, H := m.width, m.height-1
	m.rects, m.rows, m.mainAt = [panelCount]rect{}, [panelCount]int{}, rect{}
	if W < minWidth || m.height < minHeight {
		return
	}
	wide := W >= 80
	// The Status panel is two fixed lines; its substance is in the main view.
	onMain := m.inMain || m.panel == panelStatus
	side, main := true, true
	if m.zoom == zoomFull || (!wide && H < 22) {
		side, main = !onMain, onMain
	}
	var sideR, mainR rect
	switch {
	case side && main && wide:
		lw := max(28, min(48, W/3))
		if m.zoom == zoomHalf {
			lw = W / 2
			if onMain {
				lw = max(20, W/5)
			}
		}
		sideR, mainR = rect{0, 0, lw, H}, rect{lw, 0, W - lw, H}
	case side && main: // too narrow for two columns: one above the other
		sh := H / 2
		if m.zoom == zoomHalf && onMain {
			sh = max(9, H/3)
		}
		sideR, mainR = rect{0, 0, W, sh}, rect{0, sh, W, H - sh}
	case side:
		sideR = rect{0, 0, W, H}
	default:
		mainR = rect{0, 0, W, H}
	}
	if side {
		m.layoutSide(sideR)
	}
	if main {
		m.mainAt = mainR
		m.out.SetWidth(max(mainR.w-2, 1))
		m.out.SetHeight(max(mainR.h-3, 1)) // borders and the line under the title
	}
}

// layoutSide stacks the panels in r. The focused list gets the spare rows.
func (m *tuiModel) layoutSide(r rect) {
	var hs [panelCount]int
	lists := []int{panelQueue, panelHistory, panelEvents}
	focused := m.panel != panelStatus
	switch {
	case m.zoom == zoomFull && focused:
		hs[m.panel] = r.h
	default:
		rest := r.h
		if r.h >= 13 {
			hs[panelStatus] = 4
			rest -= 4
		}
		small := max(3, rest/5)
		if !focused || rest-2*small < 3 {
			small = rest / 3
		}
		for _, p := range lists {
			hs[p] = small
		}
		big := panelEvents // rounding goes to the last one
		if focused {
			big = m.panel
		}
		hs[big] = rest - 2*small
	}
	y := r.y
	for p, h := range hs {
		if h > 0 {
			m.rects[p] = rect{r.x, y, r.w, h}
			m.rows[p] = h - 2
			y += h
		}
	}
}

// --- drawing ---

func (m *tuiModel) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.WindowTitle = "pmq"
	return v
}

// box draws a bordered box of exactly w by h cells, with a title in its top
// edge and a note in its bottom edge.
func box(title, foot string, body []string, w, h int, on bool) []string {
	edge := styleEdge
	if on {
		edge = styleEdgeOn
	}
	inner := w - 2
	title = ansi.Truncate(title, max(inner-2, 0), "…")
	foot = ansi.Truncate(foot, max(inner-2, 0), "…")
	lines := make([]string, 0, h)
	top := edge.Render("╭─") + title + edge.Render(strings.Repeat("─", max(inner-1-lipgloss.Width(title), 0))+"╮")
	lines = append(lines, top)
	for i := 0; i < h-2; i++ {
		line := ""
		if i < len(body) {
			line = body[i]
		}
		lines = append(lines, edge.Render("│")+fit(line, inner)+edge.Render("│"))
	}
	bottom := edge.Render("╰"+strings.Repeat("─", max(inner-1-lipgloss.Width(foot), 0))) + foot + edge.Render("─╯")
	return append(lines, bottom)
}

func (m *tuiModel) render() string {
	W, H := m.width, m.height-1
	if W < minWidth || m.height < minHeight {
		lines := make([]string, max(m.height, 1))
		for i := range lines {
			lines[i] = fit("", W)
		}
		lines[0] = fit("pmq: the window is too small", W)
		return strings.Join(lines, "\n")
	}
	var side, main []string
	for p := 0; p < panelCount; p++ {
		if m.rects[p].h > 0 {
			side = append(side, m.panelBox(p)...)
		}
	}
	if m.mainAt.h > 0 {
		main = m.mainBox()
	}
	var lines []string
	switch {
	case len(side) > 0 && len(main) > 0 && m.mainAt.x > 0:
		for i := 0; i < H; i++ {
			lines = append(lines, side[i]+main[i])
		}
	default:
		lines = append(side, main...)
	}
	lines = append(lines, m.bottomLine())
	if m.popup != nil {
		lines = m.overlay(lines)
	}
	return strings.Join(lines, "\n")
}

func (m *tuiModel) panelBox(p int) []string {
	r := m.rects[p]
	on := m.panel == p && !m.inMain
	title := fmt.Sprintf("[%d] %s", p+1, panelNames[p])
	if on {
		title = styleEdgeOn.Render(title)
	}
	inner := r.w - 2
	var body []string
	foot := ""
	cur, n := m.cursor(p), m.length(p)
	if n > 0 {
		foot = fmt.Sprintf("%d of %d", cur+1, n)
	}
	mark := func(line string, selected bool) string {
		switch {
		case selected && on:
			return styleSel.Render(ansi.Strip(fit(line, inner)))
		case selected:
			return styleBold.Render(ansi.Strip(fit(line, inner)))
		}
		return line
	}
	switch p {
	case panelStatus:
		state := statusStyle(statusDone).Render("● serving")
		if m.state.Paused {
			state = styleWarn.Render("PAUSED")
		}
		if m.state.Approve {
			state += " " + styleWarn.Render("APPROVE")
		}
		body = append(body, state+styleDim.Render(fmt.Sprintf("  epoch %d  up %s", m.state.Epoch, uptime(time.Since(m.started)))))
		var counts []string
		for _, c := range []struct {
			label    string
			statuses []string
		}{
			{"running", []string{statusStarted}},
			{"pending", []string{statusPending}},
			{"queued", []string{statusQueued}},
			{"done", []string{statusDone}},
			{"failed", []string{statusFailed, statusTimeout, statusRejected}},
			{"stopped", []string{statusCancelled, statusInterrupted}},
		} {
			if k := m.tally(c.statuses...); k > 0 {
				counts = append(counts, statusStyle(c.statuses[0]).Render(fmt.Sprintf("%d %s", k, c.label)))
			}
		}
		if len(counts) == 0 {
			counts = []string{styleDim.Render("no requests yet")}
		}
		body = append(body, strings.Join(counts, " "))
	case panelQueue, panelHistory:
		items := m.items(p)
		idW := min(16, max(inner/3, 6))
		for i := m.top[p]; i < len(items) && len(body) < m.rows[p]; i++ {
			j := items[i]
			cmd := strings.Join(strings.Fields(j.Cmd), " ")
			if j.Bg {
				cmd = "[bg] " + cmd
			}
			icon := statusIcon(j.Status)
			line := fit(icon+" "+fit(j.ID, idW)+" "+fit(cmd, inner-2-idW-1-8)+fmt.Sprintf("%8s", jobDuration(j)), inner)
			if i != cur {
				line = statusStyle(j.Status).Render(icon) + line[len(icon):]
			}
			body = append(body, mark(line, i == cur))
		}
		if len(items) == 0 {
			empty := map[int]string{panelQueue: "nothing waiting or running", panelHistory: "nothing finished yet"}[p]
			if m.filter != "" {
				empty = "nothing matches the filter"
			}
			body = append(body, styleDim.Render(empty))
		}
	case panelEvents:
		rows := m.eventRows()
		for i := m.top[p]; i < len(rows) && len(body) < m.rows[p]; i++ {
			line := rows[i]
			switch {
			case i == cur:
			case strings.Contains(line, " ERROR "):
				line = statusStyle(statusFailed).Render(line)
			case strings.Contains(line, " WARN "):
				line = statusStyle(statusPending).Render(line)
			default:
				line = styleDim.Render(line)
			}
			body = append(body, mark(line, i == cur))
		}
		if len(rows) == 0 {
			body = append(body, styleDim.Render("no events"))
		}
	}
	if m.filter != "" && p != panelStatus {
		foot = "/" + m.filter + "  " + foot
	}
	return box(title, strings.TrimSpace(foot), body, r.w, r.h, on)
}

func (m *tuiModel) mainBox() []string {
	r := m.mainAt
	body := []string{styleDim.Render(m.sub)}
	body = append(body, strings.Split(m.out.View(), "\n")...)
	var foot []string
	if m.search != "" {
		foot = append(foot, "/"+m.search)
	}
	if strings.HasPrefix(m.outKey, "job|") && !m.follow {
		foot = append(foot, styleNotice.Render("f follows"))
	}
	if m.out.TotalLineCount() > m.out.Height() {
		foot = append(foot, fmt.Sprintf("%d%%", int(m.out.ScrollPercent()*100)))
	}
	title := m.title
	if m.zoom != zoomNormal {
		title += styleDim.Render(map[int]string{zoomHalf: "  (half)", zoomFull: "  (full)"}[m.zoom])
	}
	return box(title, strings.Join(foot, "  "), body, r.w, r.h, m.inMain)
}

// bottomLine is one line with four uses: what is being typed, a note, a key
// sequence in progress, or the keys that apply right now.
func (m *tuiModel) bottomLine() string {
	W := m.width
	switch {
	case m.mode != modeKeys:
		return fit(m.input.View(), W)
	case m.note != "" && time.Now().Before(m.noteUntil):
		return fit(styleNotice.Render(m.note), W)
	}
	// Like vim's showcmd: the count and the half-typed sequence, on the right.
	right := ""
	if m.count > 0 || m.pending != "" {
		if m.count > 0 {
			right = fmt.Sprint(m.count)
		}
		right = " " + right + m.pending + " "
	}
	var parts []string
	if m.popup == nil {
		// The keys that must not be cut off stay at the right end.
		var last []string
		for _, b := range m.barKeys() {
			desc := b.desc
			if b.short != "" {
				desc = b.short
			}
			part := styleKey.Render(b.label) + " " + styleDim.Render(desc)
			if b.last {
				last = append(last, part)
			} else {
				parts = append(parts, part)
			}
		}
		right = "  " + strings.Join(last, "  ") + " " + right
	} else if m.popup.menu {
		parts = []string{styleKey.Render("enter") + " " + styleDim.Render("run"), styleKey.Render("/") + " " + styleDim.Render("filter"), styleKey.Render("esc") + " " + styleDim.Render("close")}
	} else {
		parts = []string{styleKey.Render("enter") + " " + styleDim.Render("yes"), styleKey.Render("esc") + " " + styleDim.Render("no")}
	}
	return fit(" "+strings.Join(parts, "  "), W-lipgloss.Width(right)) + right
}

// overlay draws the popup over the middle of the screen.
func (m *tuiModel) overlay(screen []string) []string {
	W, H := m.width, m.height-1
	p := m.popup
	var body []string
	title, foot := styleEdgeOn.Render(p.title), ""
	pw := 0
	if p.menu {
		rows := m.menuRows()
		p.cur = max(0, min(len(rows)-1, p.cur))
		shown := max(1, min(len(rows), H-4))
		first := max(0, min(p.cur-shown/2, len(rows)-shown))
		pw = min(W-4, 64)
		for i := first; i < first+shown && i < len(rows); i++ {
			label, desc := " "+fit(rows[i].label, 9)+" ", fit(rows[i].desc, pw-2-11)
			if i == p.cur {
				body = append(body, styleSel.Render(label+desc))
			} else {
				body = append(body, styleKey.Render(label)+desc)
			}
		}
		if len(rows) == 0 {
			body = append(body, styleDim.Render(" no key matches"))
		}
		foot = fmt.Sprintf("%d of %d", p.cur+1, len(rows))
		if p.query != "" {
			foot = "/" + p.query + "  " + foot
		}
	} else {
		for _, l := range p.lines {
			pw = max(pw, lipgloss.Width(l)+4)
			body = append(body, " "+l)
		}
		pw = max(min(pw, W-4), min(34, W-4))
		foot = "enter yes · esc no"
	}
	ph := min(len(body)+2, H)
	lines := box(title, foot, body, pw, ph, true)
	x, y := (W-pw)/2, max((H-ph)/2, 0)
	for i, l := range lines {
		row := screen[y+i]
		screen[y+i] = ansi.Cut(row, 0, x) + "\x1b[0m" + l + "\x1b[0m" + ansi.Cut(row, x+pw, W)
	}
	return screen
}
