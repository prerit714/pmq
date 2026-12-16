// Running one command and collecting its output.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Reasons a running command is stopped, used as context causes.
var (
	errTimeout   = errors.New("time limit reached")
	errCancelled = errors.New("cancelled")
	errShutdown  = errors.New("daemon stopping")
)

// jobSpec is a request with its options resolved and checked.
type jobSpec struct {
	id        string
	cmd       string
	shell     string
	dir       string   // "" = the daemon's directory
	env       []string // nil = the daemon's environment
	stdin     string
	timeout   time.Duration
	maxOutput int
	logPath   string // where the full output goes
	logRel    string // the same, relative to the pmq directory
	maxLog    int64
}

// runJob runs spec to completion and returns its final line. It writes
// nothing but the job's output file.
func runJob(ctx context.Context, spec jobSpec) Result {
	start := time.Now()
	res := Result{ID: spec.id, Exit: -1, OutputFile: spec.logRel}

	out := &output{ht: newHeadTail(spec.maxOutput), fileMax: spec.maxLog, name: spec.logRel}
	if f, err := os.Create(spec.logPath); err == nil {
		out.file = f
	} else {
		res.OutputFile = ""
		fmt.Fprintf(out, "pmq: no output file: %v\n", err)
	}

	tctx, cancel := context.WithTimeoutCause(ctx, spec.timeout, errTimeout)
	defer cancel()

	cmd, runErr := newCommand(tctx, spec.shell, spec.cmd) // proc_unix.go / proc_windows.go
	if runErr == nil {
		cmd.Stdout = out
		cmd.Stderr = out
		cmd.Dir = spec.dir
		cmd.Env = spec.env
		if spec.stdin != "" {
			cmd.Stdin = strings.NewReader(spec.stdin)
		}
		// If the command leaves a background child holding its output pipe, do
		// not wait for that child: give up 2s after the shell itself has exited.
		cmd.WaitDelay = 2 * time.Second
		if runErr = cmd.start(); runErr == nil {
			runErr = cmd.Wait()
			cmd.release()
		}
		if cmd.ProcessState != nil {
			res.Exit = cmd.ProcessState.ExitCode()
		}
	}

	// A clean exit wins even if a timeout or a cancel raced with it: the
	// command did complete.
	cause := context.Cause(tctx)
	switch {
	case res.Exit == 0:
		res.Status = statusDone
	case errors.Is(cause, errShutdown):
		res.Status, res.Exit = statusInterrupted, -1
	case errors.Is(cause, errCancelled):
		res.Status, res.Exit = statusCancelled, -1
	case errors.Is(cause, errTimeout):
		res.Status, res.Exit = statusTimeout, -1
	default:
		res.Status = statusFailed
	}
	// Errors other than a plain non-zero exit (shell missing, WaitDelay
	// expired, ...) would otherwise be invisible to the requester.
	var exitErr *exec.ExitError
	if runErr != nil && !errors.As(runErr, &exitErr) {
		fmt.Fprintf(out, "pmq: %v\n", runErr)
	}
	res.Output, res.Truncated, res.OutputBytes = out.finish()
	res.DurationMS = time.Since(start).Milliseconds()
	return res
}

// output receives a command's combined stdout and stderr. Everything goes to
// the job's file (up to fileMax); a head and a tail are kept for the outbox.
type output struct {
	mu      sync.Mutex
	ht      *headTail
	file    *os.File
	fileMax int64
	name    string
}

// Write always reports success: returning a short write or an error would make
// os/exec stop draining the pipe and the command could block on a full pipe.
func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.file != nil {
		if room := o.fileMax - o.ht.total; room > 0 {
			q := p
			if int64(len(q)) > room {
				q = q[:room]
			}
			if _, err := o.file.Write(q); err != nil {
				o.file.Close()
				o.file = nil
			}
		}
	}
	o.ht.write(p)
	return len(p), nil
}

func (o *output) finish() (text string, truncated bool, total int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.file != nil {
		o.file.Close()
		o.file = nil
	}
	text, truncated = o.ht.render(o.name)
	return text, truncated, o.ht.total
}

// headTail keeps the first and the last bytes written to it, max in total.
// Build and test failures are at the end of the output, so the end matters
// at least as much as the start.
type headTail struct {
	max     int
	headCap int
	head    []byte
	tail    []byte // the most recent bytes after head; trimmed lazily
	total   int64
}

func newHeadTail(max int) *headTail {
	return &headTail{max: max, headCap: max / 4}
}

func (h *headTail) write(p []byte) {
	h.total += int64(len(p))
	if room := h.headCap - len(h.head); room > 0 {
		n := min(room, len(p))
		h.head = append(h.head, p[:n]...)
		p = p[n:]
	}
	tailCap := h.max - h.headCap
	if len(p) >= tailCap {
		h.tail = append(h.tail[:0], p[len(p)-tailCap:]...)
		return
	}
	h.tail = append(h.tail, p...)
	if len(h.tail) > 2*tailCap+4096 {
		h.tail = append(h.tail[:0], h.tail[len(h.tail)-tailCap:]...)
	}
}

// render returns what was kept as valid UTF-8, at most max bytes unless the
// output held invalid bytes. If bytes were dropped, one marker line between
// the head and the tail says how many.
func (h *headTail) render(file string) (string, bool) {
	if h.total <= int64(h.max) {
		return strings.ToValidUTF8(string(h.head)+string(h.tail), "�"), false
	}
	head := h.head
	// Do not cut a character in half.
	for i := len(head) - 1; i >= 0 && i >= len(head)-utf8.UTFMax; i-- {
		if utf8.RuneStart(head[i]) {
			if !utf8.FullRune(head[i:]) {
				head = head[:i]
			}
			break
		}
	}
	where := ""
	if file != "" {
		where = "; full output in " + file
	}
	marker := func(dropped int64) string {
		return fmt.Sprintf("\n[pmq: %d bytes dropped here%s]\n", dropped, where)
	}
	keep := h.max - len(head) - len(marker(h.total)) // marker(total) is the longest it can be
	tail := h.tail
	if keep < 0 {
		keep = 0
	}
	if len(tail) > keep {
		tail = tail[len(tail)-keep:]
	}
	for i := 0; i < utf8.UTFMax-1 && len(tail) > 0 && !utf8.RuneStart(tail[0]); i++ {
		tail = tail[1:]
	}
	dropped := h.total - int64(len(head)) - int64(len(tail))
	return strings.ToValidUTF8(string(head)+marker(dropped)+string(tail), "�"), true
}
