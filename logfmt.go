// A log handler for people: one aligned, optionally coloured line per event.
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
)

// prettyHandler writes records as
//
//	15:04:05 INFO  command_done   id=t1 status=done exit=0 duration_ms=12
//
// The log file keeps the JSON form; this is only for the terminal.
type prettyHandler struct {
	mu    *sync.Mutex
	w     io.Writer
	color bool
	attrs []slog.Attr
}

func newPrettyHandler(w io.Writer, color bool) *prettyHandler {
	return &prettyHandler{mu: &sync.Mutex{}, w: w, color: color}
}

const (
	ansiReset  = "\x1b[0m"
	ansiBold   = "\x1b[1m"
	ansiDim    = "\x1b[2m"
	ansiRed    = "\x1b[31m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiBlue   = "\x1b[34m"
	ansiCyan   = "\x1b[36m"
)

// statusColor is the colour that stands for a request status everywhere.
func statusColor(status string) string {
	switch status {
	case statusDone:
		return ansiGreen
	case statusFailed, statusRejected:
		return ansiRed
	case statusTimeout, statusCancelled, statusInterrupted, statusPending:
		return ansiYellow
	case statusStarted:
		return ansiBlue
	}
	return ""
}

func (h *prettyHandler) paint(code, s string) string {
	if !h.color || code == "" {
		return s
	}
	return code + s + ansiReset
}

func (h *prettyHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelInfo }

func (h *prettyHandler) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(h.paint(ansiDim, r.Time.Format("15:04:05")))
	b.WriteByte(' ')
	level, code := "INFO ", ansiCyan
	switch {
	case r.Level >= slog.LevelError:
		level, code = "ERROR", ansiRed
	case r.Level >= slog.LevelWarn:
		level, code = "WARN ", ansiYellow
	}
	b.WriteString(h.paint(code, level))
	b.WriteByte(' ')
	b.WriteString(h.paint(ansiBold, fmt.Sprintf("%-14s", r.Message)))
	attr := func(a slog.Attr) bool {
		v := a.Value.Resolve().String()
		if v == "" {
			return true
		}
		if strings.ContainsAny(v, " \t\n\"=") {
			v = strconv.Quote(v)
		}
		if a.Key == "status" {
			v = h.paint(statusColor(a.Value.String()), v)
		}
		b.WriteByte(' ')
		b.WriteString(h.paint(ansiDim, a.Key+"="))
		b.WriteString(v)
		return true
	}
	for _, a := range h.attrs {
		attr(a)
	}
	r.Attrs(attr)
	b.WriteByte('\n')
	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(h.w, b.String())
	return err
}

func (h *prettyHandler) WithAttrs(as []slog.Attr) slog.Handler {
	c := *h
	c.attrs = append(append([]slog.Attr{}, h.attrs...), as...)
	return &c
}

func (h *prettyHandler) WithGroup(string) slog.Handler { return h }

// isTerminal reports whether f is an interactive terminal.
func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// consoleHandler picks the log format for the terminal: "pretty", "json", or
// "auto" (pretty on a terminal, JSON when piped). Colour is used only on a
// terminal and never when NO_COLOR is set.
func consoleHandler(f *os.File, format string) (slog.Handler, error) {
	tty := isTerminal(f)
	switch format {
	case "json":
		return slog.NewJSONHandler(f, nil), nil
	case "auto":
		if !tty {
			return slog.NewJSONHandler(f, nil), nil
		}
	case "pretty":
	default:
		return nil, fmt.Errorf("bad -log-format %q: want auto, pretty or json", format)
	}
	color := tty && os.Getenv("NO_COLOR") == "" && enableANSI(f)
	return newPrettyHandler(f, color), nil
}
