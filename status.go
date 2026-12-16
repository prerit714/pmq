// The status file, the log file and small file helpers.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// Status is the content of status.json. The daemon replaces the file every
// Config.Heartbeat and whenever something changes, so a caller that can only
// read files can tell what the host is and whether the daemon is alive.
type Status struct {
	State          string   `json:"state"`     // "running" or "stopped"
	Heartbeat      string   `json:"heartbeat"` // RFC 3339, UTC; stale by more than 10s = not running
	PID            int      `json:"pid"`
	Version        string   `json:"version"`
	Started        string   `json:"started"`
	OS             string   `json:"os"`
	Arch           string   `json:"arch"`
	Shell          string   `json:"shell"` // default shell for commands
	ShellVersion   string   `json:"shell_version,omitempty"`
	Cwd            string   `json:"cwd"` // where commands run
	DefaultTimeout string   `json:"default_timeout"`
	MaxTimeout     string   `json:"max_timeout,omitempty"`
	MaxOutput      int      `json:"max_output"`       // default bytes of output in a result line
	MaxOutputLimit int      `json:"max_output_limit"` // most a request may ask for
	BgJobs         int      `json:"bg_jobs"`          // background commands that may run at once
	Epoch          int      `json:"epoch"`            // goes up by one on every clean
	Approve        bool     `json:"approve"`          // commands wait for the operator's approval
	Paused         bool     `json:"paused"`
	Running        []string `json:"running"` // ids
	Pending        []string `json:"pending"` // ids waiting for approval
	Queued         int      `json:"queued"`
}

func readStatus(dir string) (Status, bool) {
	var s Status
	// On Windows the file cannot be opened for the instant the daemon is
	// replacing it, so a failure is only believed after a few tries.
	for try := 0; ; try++ {
		data, err := os.ReadFile(filepath.Join(dir, statusName))
		if err == nil && json.Unmarshal(data, &s) == nil {
			return s, true
		}
		if errors.Is(err, fs.ErrNotExist) || try == 4 {
			return Status{}, false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// alive reports whether the daemon that wrote s is still serving.
func (s Status) alive() bool {
	t, err := time.Parse(time.RFC3339, s.Heartbeat)
	return err == nil && s.State == "running" && time.Since(t) < 10*time.Second
}

func (d *daemon) writeStatus(state string) {
	cwd, _ := os.Getwd()
	s := Status{
		State:          state,
		Heartbeat:      now(),
		PID:            os.Getpid(),
		Version:        version,
		Started:        d.started.UTC().Format(time.RFC3339),
		OS:             runtime.GOOS,
		Arch:           runtime.GOARCH,
		Shell:          d.cfg.Shell,
		ShellVersion:   d.shellVersion,
		Cwd:            cwd,
		DefaultTimeout: d.cfg.Timeout.String(),
		MaxOutput:      d.cfg.MaxOutput,
		MaxOutputLimit: d.cfg.MaxOutputLimit,
		BgJobs:         d.cfg.Jobs,
		Epoch:          d.epoch,
		Approve:        d.approve,
		Paused:         d.paused,
		Running:        []string{},
		Pending:        []string{},
	}
	if d.cfg.MaxTimeout > 0 {
		s.MaxTimeout = d.cfg.MaxTimeout.String()
	}
	for _, j := range d.queue {
		if j.info.Status == statusPending {
			s.Pending = append(s.Pending, j.info.ID)
		} else {
			s.Queued++
		}
	}
	for _, j := range d.runList {
		s.Running = append(s.Running, j.info.ID)
	}
	data, _ := json.MarshalIndent(s, "", "  ")
	// A failure here (a reader holding the file open on Windows) is repaired
	// by the next heartbeat.
	writeFileAtomic(filepath.Join(d.dir, statusName), append(data, '\n'))
	d.dirty = false
}

// writeFileAtomic writes data to a temporary file and renames it over path,
// so a reader sees the old content or the new, never a part.
func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// copyFile copies src to dst. A missing src is not an error.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// rotatingFile is an append-only file that moves itself to <path>.1 when it
// reaches max bytes, so the log never grows without bound.
type rotatingFile struct {
	mu   sync.Mutex
	path string
	max  int64
	f    *os.File
	size int64
}

func openRotating(path string, max int64) (*rotatingFile, error) {
	r := &rotatingFile{path: path, max: max}
	return r, r.open()
}

func (r *rotatingFile) open() error {
	f, err := os.OpenFile(r.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	r.f, r.size = f, fi.Size()
	return nil
}

func (r *rotatingFile) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return len(p), nil
	}
	if r.size > 0 && r.size+int64(len(p)) > r.max {
		r.f.Close()
		r.f = nil
		os.Remove(r.path + ".1")
		os.Rename(r.path, r.path+".1")
		if err := r.open(); err != nil {
			return len(p), nil
		}
	}
	n, err := r.f.Write(p)
	r.size += int64(n)
	return n, err
}

func (r *rotatingFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}

const maxLogFile = 10 << 20

// newLogger returns a logger that appends JSON lines to <dir>/pmq.log and
// also hands every record to console, if that is not nil.
func newLogger(dir string, console slog.Handler) (*slog.Logger, io.Closer, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, nil, err
	}
	f, err := openRotating(filepath.Join(dir, logName), maxLogFile)
	if err != nil {
		return nil, nil, err
	}
	hs := tee{slog.NewJSONHandler(f, nil)}
	if console != nil {
		hs = append(hs, console)
	}
	return slog.New(hs), f, nil
}

// tee is a slog.Handler that passes each record to several handlers.
type tee []slog.Handler

func (t tee) Enabled(ctx context.Context, l slog.Level) bool {
	for _, h := range t {
		if h.Enabled(ctx, l) {
			return true
		}
	}
	return false
}

func (t tee) Handle(ctx context.Context, r slog.Record) error {
	for _, h := range t {
		if h.Enabled(ctx, r.Level) {
			h.Handle(ctx, r.Clone())
		}
	}
	return nil
}

func (t tee) WithAttrs(as []slog.Attr) slog.Handler {
	out := make(tee, len(t))
	for i, h := range t {
		out[i] = h.WithAttrs(as)
	}
	return out
}

func (t tee) WithGroup(name string) slog.Handler {
	out := make(tee, len(t))
	for i, h := range t {
		out[i] = h.WithGroup(name)
	}
	return out
}
