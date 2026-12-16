// The client side: commands that talk to a running daemon through its files.
// They are what a person, a script or an AI assistant uses instead of writing
// JSON by hand. A client only ever appends whole lines to the inbox.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// Exit codes of the client commands, besides a command's own exit code.
const (
	exitTimeout = 124 // the command hit its time limit
	exitStopped = 125 // cancelled, rejected or interrupted
	exitPmq     = 126 // pmq itself failed: no daemon, bad usage
)

var errNoDaemon = errors.New("the pmq daemon is not running for this folder; start `pmq` on the host")

type client struct {
	dir string
}

// alive returns nil if a daemon is serving the folder.
func (c client) alive() error {
	if s, ok := readStatus(c.dir); !ok || !s.alive() {
		return errNoDaemon
	}
	return nil
}

// newID returns an id that is unique, sorts by time and is a plain file name.
func newID(prefix string) string {
	var b [3]byte
	rand.Read(b[:])
	return prefix + "-" + strconv.FormatInt(time.Now().UnixMilli(), 36) + "-" + hex.EncodeToString(b[:])
}

// submit appends req to the inbox as one line in one write.
func (c client) submit(req Request) error {
	if err := c.alive(); err != nil {
		return err
	}
	line, err := json.Marshal(req)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(c.dir, inboxName), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	// A previous writer may have left a line without its newline.
	if fi, err := f.Stat(); err == nil && fi.Size() > 0 {
		if r, err := os.Open(f.Name()); err == nil {
			last := make([]byte, 1)
			if _, err := r.ReadAt(last, fi.Size()-1); err == nil && last[0] != '\n' {
				line = append([]byte("\n"), line...)
			}
			r.Close()
		}
	}
	_, err = f.Write(append(line, '\n'))
	return err
}

// result returns the final line of id, if it has one yet.
func (c client) result(id string) (Result, bool) {
	var r Result
	data, err := os.ReadFile(filepath.Join(c.dir, jobsDirName, jobFileName(id)+".json"))
	if err != nil || json.Unmarshal(data, &r) != nil || r.ID != id {
		return r, false
	}
	return r, true
}

// wait blocks until id has a final line, ctx ends or the daemon goes away.
func (c client) wait(ctx context.Context, id string) (Result, error) {
	delay := 20 * time.Millisecond
	lastCheck := time.Now()
	for {
		if r, ok := c.result(id); ok {
			return r, nil
		}
		if time.Since(lastCheck) > 3*time.Second {
			lastCheck = time.Now()
			if err := c.alive(); err != nil {
				// It may have finished just before the daemon stopped.
				if r, ok := c.result(id); ok {
					return r, nil
				}
				return Result{}, err
			}
		}
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(delay):
		}
		if delay < 250*time.Millisecond {
			delay += 20 * time.Millisecond
		}
	}
}

// outputPath is the output file of id.
func (c client) outputPath(id string) string {
	return filepath.Join(c.dir, jobsDirName, jobFileName(id)+".log")
}

// exitCode maps a result to the exit code a client command ends with.
func exitCode(r Result) int {
	switch r.Status {
	case statusDone:
		return 0
	case statusFailed:
		if r.Exit > 0 {
			return r.Exit
		}
		return exitPmq
	case statusTimeout:
		return exitTimeout
	}
	return exitStopped
}

// --- commands ---

// clientFlags are the flags every client command has.
func clientFlags(name, usage string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet("pmq "+name, flag.ExitOnError)
	dir := fs.String("dir", ".pmq", "the pmq folder")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "usage: pmq %s %s\n", name, usage)
		fs.PrintDefaults()
	}
	return fs, dir
}

// follow copies the output file of id to w as it grows, until stop is closed.
func (c client) follow(id string, w io.Writer, stop <-chan struct{}) {
	var off int64
	buf := make([]byte, 32<<10)
	drain := func() {
		f, err := os.Open(c.outputPath(id))
		if err != nil {
			return
		}
		defer f.Close()
		for {
			n, err := f.ReadAt(buf, off)
			w.Write(buf[:n])
			off += int64(n)
			if err != nil || n == 0 {
				return
			}
		}
	}
	for {
		drain()
		select {
		case <-stop:
			drain()
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// cmdRun is `pmq run` (wait for the result) and `pmq start` (background).
func cmdRun(name string, args []string, stdout, stderr io.Writer) int {
	fs, dir := clientFlags(name, "[flags] COMMAND")
	id := fs.String("id", "", "request id (default: generated)")
	timeout := fs.String("timeout", "", "time limit, e.g. 90s (default: the daemon's)")
	cwd := fs.String("cwd", "", "working directory on the host")
	shell := fs.String("shell", "", "sh, bash, powershell, pwsh or cmd (default: the daemon's)")
	maxOut := fs.Int("max-output", 0, "bytes of output to print (default: the daemon's)")
	stdin := fs.String("stdin", "", "text for the command's standard input")
	full := fs.Bool("full", false, "print the whole output file, not the bounded output")
	live := fs.Bool("f", false, "print output while the command runs")
	bg := fs.Bool("bg", name == "start", "run beside the queue instead of in it")
	fs.Parse(args)
	if fs.NArg() == 0 {
		fs.Usage()
		return exitPmq
	}
	c := client{*dir}
	req := Request{ID: *id, Cmd: strings.Join(fs.Args(), " "), Bg: *bg, Timeout: *timeout, Cwd: *cwd, Shell: *shell, MaxOutput: *maxOut, Stdin: *stdin}
	if req.ID == "" {
		req.ID = newID("r")
	}
	if err := c.submit(req); err != nil {
		fmt.Fprintln(stderr, "pmq:", err)
		return exitPmq
	}
	if name == "start" {
		fmt.Fprintln(stdout, req.ID)
		return 0
	}
	stop, followed := make(chan struct{}), make(chan struct{})
	if *live {
		go func() { c.follow(req.ID, stdout, stop); close(followed) }()
	}
	r, err := c.wait(context.Background(), req.ID)
	close(stop)
	if *live {
		<-followed
	}
	if err != nil {
		fmt.Fprintln(stderr, "pmq:", err)
		return exitPmq
	}
	return report(c, r, *full, *live, stdout, stderr)
}

// report prints a result the way `pmq run` does and returns the exit code.
func report(c client, r Result, full, printed bool, stdout, stderr io.Writer) int {
	switch {
	case printed && r.OutputFile != "":
	case full && r.OutputFile != "":
		if f, err := os.Open(c.outputPath(r.ID)); err == nil {
			io.Copy(stdout, f)
			f.Close()
		}
	default:
		io.WriteString(stdout, r.Output)
	}
	if r.Status != statusDone {
		fmt.Fprintf(stderr, "pmq: %s %s", r.ID, r.Status)
		if r.Status == statusFailed && r.Exit >= 0 {
			fmt.Fprintf(stderr, " (exit %d)", r.Exit)
		}
		fmt.Fprintf(stderr, " after %s\n", time.Duration(r.DurationMS)*time.Millisecond)
	}
	return exitCode(r)
}

func cmdWait(args []string, stdout, stderr io.Writer) int {
	fs, dir := clientFlags("wait", "[flags] ID")
	full := fs.Bool("full", false, "print the whole output file, not the bounded output")
	fs.Parse(args)
	if fs.NArg() != 1 {
		fs.Usage()
		return exitPmq
	}
	c := client{*dir}
	if _, ok := c.result(fs.Arg(0)); !ok {
		if err := c.alive(); err != nil {
			fmt.Fprintln(stderr, "pmq:", err)
			return exitPmq
		}
	}
	r, err := c.wait(context.Background(), fs.Arg(0))
	if err != nil {
		fmt.Fprintln(stderr, "pmq:", err)
		return exitPmq
	}
	return report(c, r, *full, false, stdout, stderr)
}

// control submits a cancel or clean request and prints the daemon's answer.
func (c client) control(req Request, stdout, stderr io.Writer) int {
	if err := c.submit(req); err != nil {
		fmt.Fprintln(stderr, "pmq:", err)
		return exitPmq
	}
	r, err := c.wait(context.Background(), req.ID)
	if err != nil {
		fmt.Fprintln(stderr, "pmq:", err)
		return exitPmq
	}
	fmt.Fprint(stdout, strings.TrimPrefix(r.Output, "pmq: "))
	if r.Status != statusDone {
		return 1
	}
	return 0
}

func cmdCancel(args []string, stdout, stderr io.Writer) int {
	fs, dir := clientFlags("cancel", "[flags] ID")
	fs.Parse(args)
	if fs.NArg() != 1 {
		fs.Usage()
		return exitPmq
	}
	return client{*dir}.control(Request{ID: newID("cancel"), Cancel: fs.Arg(0)}, stdout, stderr)
}

// cmdClean asks the daemon to clean, or does it directly if none is running.
func cmdClean(args []string, stdout, stderr io.Writer) int {
	fs, dir := clientFlags("clean", "[flags]")
	force := fs.Bool("force", false, "cancel whatever is running or queued first")
	purge := fs.Bool("purge", false, "delete the old files instead of archiving them")
	fs.Parse(args)
	c := client{*dir}
	if c.alive() == nil {
		return c.control(Request{ID: newID("clean"), Clean: true, Force: *force, Purge: *purge}, stdout, stderr)
	}
	// No daemon: nothing is running, so the files can be moved here. Holding
	// the lock keeps a daemon from starting halfway through.
	lock, err := os.OpenFile(filepath.Join(c.dir, lockName), os.O_RDWR, 0o644)
	if err != nil {
		fmt.Fprintf(stderr, "pmq: %s is not a pmq folder\n", c.dir)
		return exitPmq
	}
	defer lock.Close()
	if lockFile(lock) != nil {
		fmt.Fprintln(stderr, "pmq: a daemon is starting or stopping; try again")
		return exitPmq
	}
	s, _ := readStatus(c.dir)
	rel, err := archiveQueue(c.dir, s.Epoch, *purge)
	if err != nil {
		fmt.Fprintln(stderr, "pmq: not cleaned:", err)
		return 1
	}
	s.Epoch++
	s.State, s.Running, s.Pending, s.Queued = "stopped", []string{}, []string{}, 0
	data, _ := json.MarshalIndent(s, "", "  ")
	writeFileAtomic(filepath.Join(c.dir, statusName), append(data, '\n'))
	fmt.Fprintf(stdout, "cleaned; epoch %d", s.Epoch)
	if rel != "" {
		fmt.Fprintf(stdout, "; old files are in %s", rel)
	}
	fmt.Fprintln(stdout)
	return 0
}

func cmdStatus(args []string, stdout, stderr io.Writer) int {
	fs, dir := clientFlags("status", "[flags]")
	asJSON := fs.Bool("json", false, "print status.json as it is")
	fs.Parse(args)
	s, ok := readStatus(*dir)
	if !ok {
		fmt.Fprintln(stderr, "pmq:", errNoDaemon)
		return exitPmq
	}
	if *asJSON {
		data, _ := os.ReadFile(filepath.Join(*dir, statusName))
		stdout.Write(data)
	} else {
		state := s.State
		if s.State == "running" && !s.alive() {
			state = "not responding (last heartbeat " + s.Heartbeat + ")"
		}
		fmt.Fprintf(stdout, "daemon   %s, pid %d, pmq %s, epoch %d\n", state, s.PID, s.Version, s.Epoch)
		fmt.Fprintf(stdout, "host     %s/%s, shell %s %s\n", s.OS, s.Arch, s.Shell, s.ShellVersion)
		fmt.Fprintf(stdout, "cwd      %s\n", s.Cwd)
		fmt.Fprintf(stdout, "limits   timeout %s, output %d bytes, %d background\n", s.DefaultTimeout, s.MaxOutput, s.BgJobs)
		fmt.Fprintf(stdout, "running  %d %v\n", len(s.Running), s.Running)
		fmt.Fprintf(stdout, "waiting  %d queued, %d pending approval %v\n", s.Queued, len(s.Pending), s.Pending)
	}
	if !s.alive() {
		return 1
	}
	return 0
}

// listing is one row of `pmq ps`.
type listing struct {
	ID, Status, Cmd string
	Exit            int
	DurationMS      int64
	Bg              bool
}

// list reads the inbox and the outbox and returns every request, in the
// order the inbox has them, followed by ids only the outbox knows.
func (c client) list() []listing {
	byID := map[string]*listing{}
	var order []string
	get := func(id string) *listing {
		l := byID[id]
		if l == nil {
			l = &listing{ID: id, Status: statusQueued}
			byID[id] = l
			order = append(order, id)
		}
		return l
	}
	inbox, _ := os.ReadFile(filepath.Join(c.dir, inboxName))
	for _, line := range bytes.Split(inbox, []byte("\n")) {
		var req Request
		if json.Unmarshal(line, &req) != nil || req.kind() == "" || byID[req.ID] != nil {
			continue
		}
		l := get(req.ID)
		l.Bg = req.Bg
		switch req.kind() {
		case "cmd":
			l.Cmd = req.Cmd
		case "cancel":
			l.Cmd = "(cancel " + req.Cancel + ")"
		case "clean":
			l.Cmd = "(clean)"
		}
	}
	outbox, _ := os.ReadFile(filepath.Join(c.dir, outboxName))
	for _, line := range bytes.Split(outbox, []byte("\n")) {
		// The output can be large and is not needed here.
		var r struct {
			ID         string `json:"id"`
			Status     string `json:"status"`
			Exit       int    `json:"exit"`
			DurationMS int64  `json:"duration_ms"`
		}
		if json.Unmarshal(line, &r) != nil || r.ID == "" {
			continue
		}
		l := get(r.ID)
		l.Status, l.Exit, l.DurationMS = r.Status, r.Exit, r.DurationMS
	}
	out := make([]listing, len(order))
	for i, id := range order {
		out[i] = *byID[id]
	}
	return out
}

func cmdPs(args []string, stdout, stderr io.Writer) int {
	fs, dir := clientFlags("ps", "[flags]")
	all := fs.Bool("a", false, "show every request, not only the last 20")
	fs.Parse(args)
	rows := client{*dir}.list()
	if !*all && len(rows) > 20 {
		rows = rows[len(rows)-20:]
	}
	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tSTATUS\tEXIT\tTIME\tCOMMAND")
	for _, l := range rows {
		exit, dur := "", ""
		if isFinal(l.Status) {
			exit = strconv.Itoa(l.Exit)
			dur = (time.Duration(l.DurationMS) * time.Millisecond).String()
		}
		cmd := strings.Join(strings.Fields(l.Cmd), " ")
		if len(cmd) > 60 {
			cmd = cmd[:57] + "..."
		}
		if l.Bg {
			cmd = "[bg] " + cmd
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", l.ID, l.Status, exit, dur, cmd)
	}
	w.Flush()
	return 0
}

func cmdLogs(args []string, stdout, stderr io.Writer) int {
	fs, dir := clientFlags("logs", "[flags] ID")
	live := fs.Bool("f", false, "keep printing until the command ends")
	fs.Parse(args)
	if fs.NArg() != 1 {
		fs.Usage()
		return exitPmq
	}
	c, id := client{*dir}, fs.Arg(0)
	if _, err := os.Stat(c.outputPath(id)); err != nil {
		fmt.Fprintf(stderr, "pmq: no output for %q\n", id)
		return exitPmq
	}
	stop := make(chan struct{})
	if *live {
		go func() {
			c.wait(context.Background(), id)
			close(stop)
		}()
	} else {
		close(stop)
	}
	c.follow(id, stdout, stop)
	return 0
}
