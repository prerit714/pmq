// The daemon: one event loop that owns all state.
//
// How it works:
//
//   - Callers append requests to inbox.jsonl; only the daemon writes
//     outbox.jsonl, from this one goroutine, one write per line.
//   - The outbox is the only state. An id that has a "started" or a final
//     line in it is never run again. On start everything is rebuilt from the
//     files, and an id left at "started" is closed as "interrupted".
//   - Every poll the whole inbox is re-read (it may have been rewritten, not
//     just appended to). New commands join the queue; cancel and clean
//     requests are handled at once, even while a command runs.
//   - Commands in the queue run one at a time, in file order. A command with
//     "bg" runs beside the queue, up to Config.Jobs at once.
//   - Each command runs in its own goroutine (job.go) and reports back on a
//     channel. The loop writes "started" before the command begins and the
//     final line when it ends.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Config is everything Run needs. Zero values get the defaults noted.
type Config struct {
	Dir            string        // holds the inbox, the outbox, the log and the job files
	Shell          string        // sh, bash, powershell, pwsh or cmd; "" = platform default
	Timeout        time.Duration // per command, unless the request says otherwise; 0 = 5m
	MaxTimeout     time.Duration // upper bound for a request's "timeout"; 0 = none
	Poll           time.Duration // inbox check interval; 0 = 250ms
	Heartbeat      time.Duration // status file refresh interval; 0 = 2s
	MaxOutput      int           // bytes of output in a result line; 0 = 64 KiB
	MaxOutputLimit int           // most a request's "max_output" may ask for; 0 = 1 MiB
	MaxLog         int64         // bytes kept in a job's output file; 0 = 256 MiB
	Jobs           int           // background commands that may run at once; 0 = 4
	Approve        bool          // commands wait for approval (Action "approve")
	Allow          []string      // command prefixes that need no approval
	Log            *slog.Logger  // nil = discard
	OnEvent        func(Event)   // called from the daemon's goroutine; must not block
	Actions        <-chan Action // operator commands; may be nil
}

func (c Config) withDefaults() Config {
	def := func(v *time.Duration, d time.Duration) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&c.Timeout, 5*time.Minute)
	def(&c.Poll, 250*time.Millisecond)
	def(&c.Heartbeat, 2*time.Second)
	if c.Shell == "" {
		c.Shell = defaultShell()
	}
	if c.MaxOutput <= 0 {
		c.MaxOutput = 64 << 10
	}
	if c.MaxOutputLimit <= 0 {
		c.MaxOutputLimit = max(1<<20, c.MaxOutput)
	}
	if c.MaxLog <= 0 {
		c.MaxLog = 256 << 20
	}
	if c.Jobs <= 0 {
		c.Jobs = 4
	}
	if c.Log == nil {
		c.Log = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	return c
}

// job is a command that has been read from the inbox and has no final line yet.
type job struct {
	req    Request
	info   JobInfo
	cancel context.CancelCauseFunc // set while running
}

type jobDone struct {
	j   *job
	res Result
}

// daemon is the state of one Run call. Only Run's goroutine touches it.
type daemon struct {
	cfg    Config
	log    *slog.Logger
	dir    string
	inbox  string   // path; re-read on every poll
	outbox *os.File // opened with O_APPEND

	handled map[string]bool    // ids that have a "started" or a final line
	jobs    map[string]*job    // ids that are queued, pending or running
	queue   []*job             // not started yet, in arrival order
	runList []*job             // running, in start order
	fg      *job               // the running command of the serial queue, if any
	bg      int                // running background commands
	noted   map[string]bool    // ids whose "pending" line is in the outbox
	hist    map[string]JobInfo // ids from an earlier daemon whose command is not known yet
	warned  map[string]bool    // bad inbox lines already logged

	done     chan jobDone
	jobsCtx  context.Context // parent of every running command
	stopJobs context.CancelCauseFunc
	probe    chan string // the shell's version, found in the background

	approve  bool
	paused   bool
	cleaning *Request // a clean waiting for running commands to end
	epoch    int
	dirty    bool // the status file is out of date

	started      time.Time
	shellVersion string

	// The inbox as last read, to skip reading it when nothing changed.
	inSize    int64
	inMod     time.Time
	inSettled bool
}

// Run serves the inbox until ctx is cancelled. It returns nil on cancellation
// and an error only if the daemon cannot work.
func Run(ctx context.Context, cfg Config) error {
	cfg = cfg.withDefaults()
	d := &daemon{
		cfg:     cfg,
		log:     cfg.Log,
		dir:     cfg.Dir,
		inbox:   filepath.Join(cfg.Dir, inboxName),
		done:    make(chan jobDone),
		probe:   make(chan string, 1),
		approve: cfg.Approve,
		started: time.Now(),
	}
	d.reset()
	d.jobsCtx, d.stopJobs = context.WithCancelCause(context.Background())
	defer d.stopJobs(errShutdown)

	if err := os.MkdirAll(filepath.Join(d.dir, jobsDirName), 0o755); err != nil {
		return err
	}

	// One daemon per folder: two would run every command twice.
	lock, err := os.OpenFile(filepath.Join(d.dir, lockName), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := lockFile(lock); err != nil {
		who := ""
		if s, ok := readStatus(d.dir); ok && s.alive() {
			who = fmt.Sprintf(" (pid %d)", s.PID)
		}
		return fmt.Errorf("another pmq%s is already serving %s", who, d.dir)
	}
	if s, ok := readStatus(d.dir); ok {
		d.epoch = s.Epoch
	}

	// Create the inbox if missing so callers have a file to append to.
	f, err := os.OpenFile(d.inbox, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	f.Close()
	os.WriteFile(filepath.Join(d.dir, helperName), helperScript, 0o755)

	if err := d.openOutbox(); err != nil {
		return err
	}
	defer func() { d.outbox.Close() }()

	cwd, _ := os.Getwd()
	d.log.Info("daemon_start", "dir", d.dir, "cwd", cwd, "shell", cfg.Shell,
		"timeout", cfg.Timeout.String(), "pid", os.Getpid(), "version", version)
	d.emit(Event{Kind: "state"})
	go func() { d.probe <- shellVersion(cfg.Shell) }()

	poll := time.NewTicker(cfg.Poll)
	defer poll.Stop()
	beat := time.NewTicker(cfg.Heartbeat)
	defer beat.Stop()

	// Scan first, then wait: requests already in the inbox start at once.
	d.dirty = true
	err = d.scanInbox()
	for err == nil {
		if err = d.schedule(); err != nil {
			break
		}
		if d.dirty {
			d.writeStatus("running")
		}
		select {
		case <-ctx.Done():
			d.shutdown()
			d.log.Info("daemon_stop", "reason", "signal")
			return nil
		case <-poll.C:
			err = d.scanInbox()
		case jd := <-d.done:
			err = d.finish(jd)
		case a := <-cfg.Actions:
			err = d.act(a)
		case v := <-d.probe:
			d.shellVersion, d.dirty = v, true
		case <-beat.C:
			d.dirty = true
		}
	}
	d.log.Error("error", "op", "serve", "err", err.Error())
	d.shutdown()
	return err
}

// reset empties everything that describes the current inbox and outbox.
func (d *daemon) reset() {
	d.handled = map[string]bool{}
	d.jobs = map[string]*job{}
	d.queue = nil
	d.noted = map[string]bool{}
	d.hist = map[string]JobInfo{}
	d.warned = map[string]bool{}
	d.inSize, d.inMod, d.inSettled = 0, time.Time{}, false
}

// shutdown stops every running command, records each as interrupted and
// marks the daemon stopped. Queued requests are left for the next daemon.
func (d *daemon) shutdown() {
	d.stopJobs(errShutdown)
	for len(d.runList) > 0 {
		d.finish(<-d.done)
	}
	d.writeStatus("stopped")
}

func (d *daemon) emit(e Event) {
	if d.cfg.OnEvent == nil {
		return
	}
	e.State = DaemonState{Approve: d.approve, Paused: d.paused, Epoch: d.epoch}
	d.cfg.OnEvent(e)
}

func (d *daemon) outboxPath() string { return filepath.Join(d.dir, outboxName) }

// openOutbox opens the outbox for appending, loads the handled ids from it and
// closes any id that was left at "started" by a previous daemon.
func (d *daemon) openOutbox() error {
	data, err := os.ReadFile(d.outboxPath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	d.outbox, err = os.OpenFile(d.outboxPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	// A previous daemon may have died mid-write; keep the next line valid.
	if len(data) > 0 && data[len(data)-1] != '\n' {
		if _, err := d.outbox.Write([]byte("\n")); err != nil {
			return err
		}
	}

	// Lines that do not parse (a torn write) are ignored.
	last := map[string]Result{} // id -> its last line
	var order []string          // ids in first-seen order, for stable recovery output
	for _, line := range bytes.Split(data, []byte("\n")) {
		var r Result
		if json.Unmarshal(line, &r) != nil || r.ID == "" {
			continue
		}
		if _, seen := last[r.ID]; !seen {
			order = append(order, r.ID)
		}
		r.Output = ""
		last[r.ID] = r
	}
	for _, id := range order {
		r := last[id]
		if r.Status == statusPending {
			// Never started: it is queued again when the inbox is read.
			d.noted[id] = true
			continue
		}
		d.handled[id] = true
		info := JobInfo{ID: id, Kind: "cmd", Status: r.Status, Name: jobFileName(id), Exit: r.Exit, DurationMS: r.DurationMS}
		info.End, _ = time.Parse(time.RFC3339, r.Time)
		if r.Status == statusStarted {
			info.Start, info.End = info.End, time.Time{}
			res := Result{ID: id, Status: statusInterrupted, Exit: -1, OutputFile: r.OutputFile,
				Output: "pmq: daemon stopped while this command was running; it was not re-run\n"}
			if err := d.final(&info, res); err != nil {
				return err
			}
			d.log.Warn("recovered_interrupted", "id", id)
		} else {
			d.emit(Event{Kind: "job", Job: info})
		}
		d.hist[id] = info
	}
	return nil
}

// scanInbox re-reads the whole inbox and takes in every request it has not
// seen, in file order. The inbox may be appended to or rewritten freely.
func (d *daemon) scanInbox() error {
	if d.cleaning != nil {
		return nil // the inbox is about to be emptied
	}
	fi, err := os.Stat(d.inbox)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if d.inSettled && fi.Size() == d.inSize && fi.ModTime().Equal(d.inMod) {
		return nil
	}
	data, err := os.ReadFile(d.inbox)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	// A file changed a moment ago can change again without its size or time
	// stamp showing it, so only an older file is trusted to be unchanged.
	d.inSize, d.inMod = fi.Size(), fi.ModTime()
	d.inSettled = time.Since(fi.ModTime()) > 3*time.Second

	lines := bytes.Split(data, []byte("\n"))
	// The last element is either empty or a line still being written.
	lines = lines[:len(lines)-1]

	for i, line := range lines {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var req Request
		reason := ""
		if err := json.Unmarshal(line, &req); err != nil {
			reason = err.Error()
		} else if req.ID == "" {
			reason = `"id" is required`
		} else if req.kind() == "" {
			reason = `exactly one of "cmd", "cancel" and "clean" is required`
		}
		if reason != "" {
			// Log a bad line once, not on every poll.
			if !d.warned[string(line)] {
				d.warned[string(line)] = true
				d.log.Warn("inbox_bad_line", "line", i+1, "reason", reason)
			}
			continue
		}
		if d.handled[req.ID] {
			d.backfill(req)
			continue
		}
		if d.jobs[req.ID] != nil {
			continue
		}
		switch req.kind() {
		case "cmd":
			err = d.enqueue(req)
		case "cancel":
			err = d.cancelRequest(req)
		case "clean":
			err = d.cleanRequest(req)
		}
		if err != nil {
			return err
		}
		if d.cleaning != nil {
			return nil // the rest of this inbox is being discarded
		}
	}
	return nil
}

// backfill tells observers the command of a request that an earlier daemon
// handled: the outbox has its status, only the inbox has its command.
func (d *daemon) backfill(req Request) {
	info, ok := d.hist[req.ID]
	if !ok {
		return
	}
	delete(d.hist, req.ID)
	info.Kind, info.Bg = req.kind(), req.Bg
	switch info.Kind {
	case "cmd":
		info.Cmd = req.Cmd
	case "cancel":
		info.Cmd = "cancel " + req.Cancel
	case "clean":
		info.Cmd = "clean"
	}
	d.emit(Event{Kind: "job", Job: info})
}

// enqueue puts a command in the queue, or holds it for approval.
func (d *daemon) enqueue(req Request) error {
	j := &job{req: req, info: JobInfo{ID: req.ID, Cmd: req.Cmd, Kind: "cmd", Status: statusQueued, Bg: req.Bg, Name: jobFileName(req.ID)}}
	if d.approve && !d.allowed(req.Cmd) {
		j.info.Status = statusPending
		if !d.noted[req.ID] {
			if err := d.appendOutbox(&Progress{ID: req.ID, Status: statusPending, Time: now()}); err != nil {
				return err
			}
			d.noted[req.ID] = true
		}
		d.log.Info("approval_pending", "id", req.ID, "cmd", req.Cmd)
	}
	d.jobs[req.ID] = j
	d.queue = append(d.queue, j)
	d.dirty = true
	d.emit(Event{Kind: "job", Job: j.info})
	return nil
}

// allowed reports whether cmd may run without approval: it starts with an
// allowed prefix and has nothing in it that could chain a second command.
func (d *daemon) allowed(cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if strings.ContainsAny(cmd, ";&|<>`$\n\r(){}") {
		return false
	}
	for _, p := range d.cfg.Allow {
		if p = strings.TrimSpace(p); p != "" && (cmd == p || strings.HasPrefix(cmd, p+" ")) {
			return true
		}
	}
	return false
}

// schedule starts every queued command that may run now.
func (d *daemon) schedule() error {
	if d.cleaning != nil {
		if len(d.runList) > 0 {
			return nil
		}
		req := *d.cleaning
		d.cleaning = nil
		return d.clean(req)
	}
	if d.paused || len(d.queue) == 0 {
		return nil
	}
	fgFree := d.fg == nil
	var keep []*job
	for _, j := range d.queue {
		wait := false
		switch {
		case j.info.Status == statusPending:
			wait = true
		case j.req.Bg:
			wait = d.bg >= d.cfg.Jobs
		default:
			wait = !fgFree
		}
		if wait {
			if !j.req.Bg {
				fgFree = false // nothing in the serial queue may overtake it
			}
			keep = append(keep, j)
			continue
		}
		started, err := d.start(j)
		if err != nil {
			return err
		}
		if started && !j.req.Bg {
			fgFree = false
		}
	}
	d.queue = keep
	return nil
}

// resolve checks a request's options and fills in the defaults.
func (d *daemon) resolve(req Request, name string) (jobSpec, error) {
	rel := jobsDirName + "/" + name + ".log"
	spec := jobSpec{
		id:        req.ID,
		cmd:       req.Cmd,
		shell:     d.cfg.Shell,
		dir:       req.Cwd,
		stdin:     req.Stdin,
		timeout:   d.cfg.Timeout,
		maxOutput: d.cfg.MaxOutput,
		logRel:    rel,
		logPath:   filepath.Join(d.dir, filepath.FromSlash(rel)),
		maxLog:    d.cfg.MaxLog,
	}
	if req.Shell != "" {
		if !validShell(req.Shell) {
			return spec, fmt.Errorf(`bad "shell" %q: want sh, bash, powershell, pwsh or cmd`, req.Shell)
		}
		spec.shell = req.Shell
	}
	if req.Timeout != "" {
		t, err := time.ParseDuration(req.Timeout)
		if err != nil || t <= 0 {
			return spec, fmt.Errorf(`bad "timeout" %q: want a duration such as "90s" or "10m"`, req.Timeout)
		}
		spec.timeout = t
	}
	if d.cfg.MaxTimeout > 0 && spec.timeout > d.cfg.MaxTimeout {
		spec.timeout = d.cfg.MaxTimeout
	}
	if req.MaxOutput < 0 {
		return spec, fmt.Errorf(`bad "max_output" %d: want a positive number of bytes`, req.MaxOutput)
	}
	if req.MaxOutput > 0 {
		spec.maxOutput = min(req.MaxOutput, d.cfg.MaxOutputLimit)
	}
	if req.Cwd != "" {
		if fi, err := os.Stat(req.Cwd); err != nil || !fi.IsDir() {
			return spec, fmt.Errorf(`bad "cwd" %q: not a directory`, req.Cwd)
		}
	}
	if len(req.Env) > 0 {
		spec.env = os.Environ()
		for k, v := range req.Env {
			if k == "" || strings.ContainsAny(k, "=\x00") || strings.Contains(v, "\x00") {
				return spec, fmt.Errorf(`bad "env" name %q`, k)
			}
			spec.env = append(spec.env, k+"="+v)
		}
	}
	return spec, nil
}

// start begins a command. A request with bad options gets its final line
// here and is not started. The returned error is only about the outbox: if
// results cannot be recorded, the daemon must stop.
func (d *daemon) start(j *job) (bool, error) {
	id := j.info.ID
	spec, err := d.resolve(j.req, j.info.Name)
	if err != nil {
		d.log.Warn("bad_request", "id", id, "reason", err.Error())
		return false, d.final(&j.info, Result{ID: id, Status: statusFailed, Exit: -1, Output: "pmq: " + err.Error() + "\n"})
	}
	// An old result file would look like this run's result to a reader.
	os.Remove(filepath.Join(d.dir, jobsDirName, j.info.Name+".json"))

	// Record "started" before running: from here on this id is never run
	// again, even if the daemon is killed before the command finishes.
	j.info.Start = time.Now()
	j.info.Status = statusStarted
	if err := d.appendOutbox(&Progress{ID: id, Status: statusStarted, OutputFile: spec.logRel, Time: j.info.Start.UTC().Format(time.RFC3339)}); err != nil {
		return false, err
	}
	d.handled[id] = true
	d.log.Info("command_start", "id", id, "cmd", j.req.Cmd, "bg", j.req.Bg, "shell", spec.shell, "timeout", spec.timeout.String())

	ctx, cancel := context.WithCancelCause(d.jobsCtx)
	j.cancel = cancel
	d.runList = append(d.runList, j)
	if j.req.Bg {
		d.bg++
	} else {
		d.fg = j
	}
	d.dirty = true
	d.emit(Event{Kind: "job", Job: j.info})
	go func() { d.done <- jobDone{j, runJob(ctx, spec)} }()
	return true, nil
}

// finish records the result of a command that has ended.
func (d *daemon) finish(jd jobDone) error {
	j := jd.j
	j.cancel(nil)
	for i, r := range d.runList {
		if r == j {
			d.runList = append(d.runList[:i], d.runList[i+1:]...)
			break
		}
	}
	if j.req.Bg {
		d.bg--
	} else if d.fg == j {
		d.fg = nil
	}
	res := jd.res
	err := d.final(&j.info, res)
	d.log.Info("command_done", "id", res.ID, "status", res.Status, "exit", res.Exit,
		"duration_ms", res.DurationMS, "output_bytes", res.OutputBytes, "truncated", res.Truncated)
	return err
}

// final writes the one final line of an id, to the outbox and to its result
// file, and tells observers.
func (d *daemon) final(info *JobInfo, res Result) error {
	res.Time = now()
	if err := d.appendOutbox(&res); err != nil {
		return err
	}
	d.handled[res.ID] = true
	delete(d.jobs, res.ID)
	d.dirty = true

	// The result file is a convenience for callers; the outbox is the record.
	if data, err := json.Marshal(&res); err == nil {
		writeFileAtomic(filepath.Join(d.dir, jobsDirName, jobFileName(res.ID)+".json"), append(data, '\n'))
	}

	info.Status, info.Exit, info.DurationMS, info.End = res.Status, res.Exit, res.DurationMS, time.Now()
	d.emit(Event{Kind: "job", Job: *info})
	return nil
}

// control writes the final line of a cancel or clean request.
func (d *daemon) control(req Request, what string, ok bool, msg string) error {
	info := JobInfo{ID: req.ID, Cmd: what, Kind: req.kind(), Name: jobFileName(req.ID), Start: time.Now()}
	res := Result{ID: req.ID, Status: statusDone, Output: "pmq: " + msg + "\n"}
	if !ok {
		res.Status, res.Exit = statusFailed, 1
	}
	return d.final(&info, res)
}

// unqueue removes a command that has not started and gives it a final line.
func (d *daemon) unqueue(j *job, status, msg string) error {
	for i, q := range d.queue {
		if q == j {
			d.queue = append(d.queue[:i:i], d.queue[i+1:]...)
			break
		}
	}
	return d.final(&j.info, Result{ID: j.info.ID, Status: status, Exit: -1, Output: "pmq: " + msg + "\n"})
}

// cancelJob stops the command with the given id if it has not ended. It
// reports what it did and whether there was anything to cancel.
func (d *daemon) cancelJob(id string) (string, bool, error) {
	j := d.jobs[id]
	switch {
	case j != nil && j.cancel != nil:
		// Its final line is written when the process tree is gone.
		j.cancel(errCancelled)
		return fmt.Sprintf("cancelling %q, which was running", id), true, nil
	case j != nil:
		err := d.unqueue(j, statusCancelled, "cancelled before it started")
		return fmt.Sprintf("cancelled %q before it started", id), true, err
	case d.handled[id]:
		return fmt.Sprintf("nothing to cancel: %q has already ended", id), false, nil
	}
	return fmt.Sprintf("nothing to cancel: no request with id %q", id), false, nil
}

func (d *daemon) cancelRequest(req Request) error {
	msg, ok, err := d.cancelJob(req.Cancel)
	if err != nil {
		return err
	}
	d.log.Info("cancel", "id", req.ID, "target", req.Cancel, "result", msg)
	return d.control(req, "cancel "+req.Cancel, ok, msg)
}

// cleanRequest starts a clean: it stops everything, and schedule does the
// rest once nothing is running.
func (d *daemon) cleanRequest(req Request) error {
	if busy := len(d.runList) + len(d.queue); busy > 0 && !req.Force {
		msg := fmt.Sprintf("not cleaned: %d running, %d waiting; cancel them or use \"force\"", len(d.runList), len(d.queue))
		d.log.Warn("clean_refused", "id", req.ID, "running", len(d.runList), "waiting", len(d.queue))
		return d.control(req, "clean", false, msg)
	}
	for len(d.queue) > 0 {
		if err := d.unqueue(d.queue[0], statusCancelled, "cancelled by a clean"); err != nil {
			return err
		}
	}
	for _, j := range d.runList {
		j.cancel(errCancelled)
	}
	d.cleaning = &req
	return nil
}

// clean archives (or deletes) the inbox, the outbox and the job files and
// starts a new epoch, in which ids may be used again.
func (d *daemon) clean(req Request) error {
	d.outbox.Close()
	rel, cleanErr := archiveQueue(d.dir, d.epoch, req.Purge)
	var err error
	if d.outbox, err = os.OpenFile(d.outboxPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err != nil {
		return err
	}
	if cleanErr != nil {
		return d.control(req, "clean", false, "not cleaned: "+cleanErr.Error())
	}
	d.reset()
	d.epoch++
	msg := fmt.Sprintf("cleaned; epoch %d", d.epoch)
	if rel != "" {
		msg += "; old files are in " + rel
	}
	d.log.Info("clean", "id", req.ID, "epoch", d.epoch, "archive", rel)
	d.emit(Event{Kind: "clean"})
	return d.control(req, "clean", true, msg)
}

// archiveQueue moves the inbox, the outbox and the job files of dir into a
// new folder under archive/ (or deletes them, with purge) and leaves an empty
// queue behind. It returns the archive folder, relative to dir. Nothing may
// have the outbox open for writing.
func archiveQueue(dir string, epoch int, purge bool) (string, error) {
	inbox, outbox, jobs := filepath.Join(dir, inboxName), filepath.Join(dir, outboxName), filepath.Join(dir, jobsDirName)
	rel := ""
	if !purge {
		rel = archiveName + "/" + time.Now().UTC().Format("20060102T150405Z") + fmt.Sprintf("-epoch%d", epoch)
		dest := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(dest, 0o755); err != nil {
			return "", err
		}
		// The inbox is copied and emptied in place, so a caller that holds it
		// open keeps appending to the same file.
		if err := copyFile(inbox, filepath.Join(dest, inboxName)); err != nil {
			return "", err
		}
		if os.Rename(outbox, filepath.Join(dest, outboxName)) != nil {
			if err := copyFile(outbox, filepath.Join(dest, outboxName)); err != nil {
				return "", err
			}
		}
		os.Rename(jobs, filepath.Join(dest, jobsDirName))
	}
	os.RemoveAll(jobs)
	if err := os.Truncate(inbox, 0); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if os.Remove(outbox) != nil {
		os.Truncate(outbox, 0) // held open by a reader: empty it instead
	}
	return rel, os.MkdirAll(jobs, 0o755)
}

// act carries out an operator's command.
func (d *daemon) act(a Action) error {
	d.dirty = true
	switch a.Kind {
	case "cancel":
		msg, _, err := d.cancelJob(a.ID)
		d.log.Info("cancel", "id", "", "target", a.ID, "result", msg)
		return err
	case "approve":
		if j := d.jobs[a.ID]; j != nil && j.info.Status == statusPending {
			j.info.Status = statusQueued
			d.log.Info("approved", "id", a.ID)
			d.emit(Event{Kind: "job", Job: j.info})
		}
	case "reject":
		if j := d.jobs[a.ID]; j != nil && j.info.Status == statusPending {
			d.log.Info("rejected", "id", a.ID)
			return d.unqueue(j, statusRejected, "rejected by the operator; the command was not run")
		}
	case "approve_mode":
		d.approve = a.On
		if !a.On {
			for _, j := range d.queue {
				if j.info.Status == statusPending {
					j.info.Status = statusQueued
					d.emit(Event{Kind: "job", Job: j.info})
				}
			}
		}
		d.log.Info("approve_mode", "on", a.On)
		d.emit(Event{Kind: "state"})
	case "pause":
		d.paused = a.On
		d.log.Info("pause", "on", a.On)
		d.emit(Event{Kind: "state"})
	case "clean":
		return d.cleanRequest(Request{ID: fmt.Sprintf("clean-%d", time.Now().UnixMilli()), Clean: true, Force: a.Force, Purge: a.Purge})
	}
	return nil
}

// appendOutbox writes v as one JSON line with a single write call.
func (d *daemon) appendOutbox(v any) error {
	// Encode into memory first so the file sees one write of one full line;
	// a reader never finds half a line unless the daemon is killed mid-write.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // keep <, > and & readable in command output
	if err := enc.Encode(v); err != nil {
		return err
	}
	if _, err := d.outbox.Write(buf.Bytes()); err != nil {
		d.log.Error("error", "op", "append_outbox", "err", err.Error())
		return err
	}
	return nil
}

// shellVersion asks the shell for its version; "" if it does not say.
func shellVersion(shell string) string {
	var script string
	switch shell {
	case shellPowerShell, shellPwsh:
		script = "$PSVersionTable.PSVersion.ToString()"
	case shellBash:
		script = `echo "$BASH_VERSION"`
	default:
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	argv, err := shellArgv(shell, script)
	if err != nil {
		return ""
	}
	out, _ := exec.CommandContext(ctx, argv[0], argv[1:]...).Output()
	return strings.TrimSpace(string(out))
}
