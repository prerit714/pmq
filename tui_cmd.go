// The ":" command line of the TUI.
package main

import (
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
)

// cmdHelp is shown for ":help" and after a command that is not one.
const cmdHelp = ":run CMD  :bg CMD  :cancel ID  :clean[!]  :pause  :resume  :approve on|off  :N  :q[!]"

// command runs one line typed after ":".
func (m *tuiModel) command(line string) tea.Cmd {
	line = strings.TrimSpace(line)
	if line == "" {
		return nil
	}
	// ":!cmd" needs no space, as in vim.
	if strings.HasPrefix(line, "!") {
		line = "run " + line[1:]
	}
	name, arg, _ := strings.Cut(line, " ")
	arg = strings.TrimSpace(arg)
	needArg := func(what string) bool {
		if arg == "" {
			m.say(":%s needs %s", name, what)
		}
		return arg != ""
	}
	switch name {
	case "q", "quit":
		return m.quit(false)
	case "q!", "quit!":
		return tea.Quit
	case "run":
		if needArg("a command") {
			m.submit(arg, false)
		}
	case "bg":
		if needArg("a command") {
			m.submit(arg, true)
		}
	case "cancel":
		if needArg("an id") {
			m.send(Action{Kind: "cancel", ID: arg})
			m.say("cancelling %s", arg)
		}
	case "clean":
		// Without "!" the daemon refuses while requests are unfinished; say so
		// here instead of leaving it to a line among the events.
		if busy := m.tally(statusStarted, statusQueued, statusPending); busy > 0 {
			m.say("not cleaned: %s; :clean! cancels them first", plural(busy, "unfinished request"))
			break
		}
		m.send(Action{Kind: "clean"})
	case "clean!":
		m.send(Action{Kind: "clean", Force: true})
	case "pause":
		m.send(Action{Kind: "pause", On: true})
	case "resume":
		m.send(Action{Kind: "pause", On: false})
	case "approve":
		switch arg {
		case "on", "off":
			m.send(Action{Kind: "approve_mode", On: arg == "on"})
		default:
			m.say(":approve needs on or off")
		}
	case "help", "h":
		m.say("%s", cmdHelp)
	default:
		if n, err := strconv.Atoi(name); err == nil && arg == "" {
			m.jump(n)
			return nil
		}
		m.say("not a command: %s    %s", name, cmdHelp)
	}
	return nil
}
