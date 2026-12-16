// The file protocol: names, request and result shapes, statuses.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"time"
)

const version = "0.2.0"

// File names inside Config.Dir.
const (
	inboxName   = "inbox.jsonl"
	outboxName  = "outbox.jsonl"
	logName     = "pmq.log"
	statusName  = "status.json"
	lockName    = "daemon.lock"
	helperName  = "pmq.sh"
	jobsDirName = "jobs"    // <name>.log (live output) and <name>.json (final result)
	archiveName = "archive" // one folder per clean
)

// Values of the "status" field in the outbox.
//
// statusPending and statusStarted are progress lines. Every id ends with
// exactly one of the others.
const (
	statusPending     = "pending"     // waiting for the operator's approval
	statusStarted     = "started"     // running now
	statusDone        = "done"        // exit code 0
	statusFailed      = "failed"      // non-zero exit code, could not start, or bad options
	statusTimeout     = "timeout"     // killed after its time limit
	statusInterrupted = "interrupted" // daemon stopped or died mid-command
	statusCancelled   = "cancelled"   // stopped by a cancel request or the operator
	statusRejected    = "rejected"    // refused by the operator; never started
)

// statusQueued is not written to the outbox; it is the state of a request
// that has been read and is waiting its turn.
const statusQueued = "queued"

func isFinal(status string) bool {
	switch status {
	case "", statusQueued, statusPending, statusStarted:
		return false
	}
	return true
}

// Request is one line of inbox.jsonl. "id" is required, together with exactly
// one of "cmd", "cancel" and "clean". Everything else is optional.
type Request struct {
	ID string `json:"id"`

	// Run a command.
	Cmd       string            `json:"cmd,omitempty"`
	Bg        bool              `json:"bg,omitempty"`         // run alongside the queue instead of in it
	Timeout   string            `json:"timeout,omitempty"`    // Go duration, e.g. "90s"
	Cwd       string            `json:"cwd,omitempty"`        // relative to the daemon's directory, or absolute
	Env       map[string]string `json:"env,omitempty"`        // added to the daemon's environment
	Shell     string            `json:"shell,omitempty"`      // sh, bash, powershell, pwsh, cmd
	MaxOutput int               `json:"max_output,omitempty"` // bytes of output kept in the result line
	Stdin     string            `json:"stdin,omitempty"`      // text fed to the command's standard input

	// Cancel the request with this id.
	Cancel string `json:"cancel,omitempty"`

	// Archive the inbox, the outbox and the job files, and start empty.
	Clean bool `json:"clean,omitempty"`
	Force bool `json:"force,omitempty"` // clean even if requests are running or queued
	Purge bool `json:"purge,omitempty"` // delete instead of archiving
}

// kind reports what the request asks for, or "" if it is not valid.
func (r *Request) kind() string {
	n := 0
	k := ""
	if r.Cmd != "" {
		n, k = n+1, "cmd"
	}
	if r.Cancel != "" {
		n, k = n+1, "cancel"
	}
	if r.Clean {
		n, k = n+1, "clean"
	}
	if r.ID == "" || n != 1 {
		return ""
	}
	return k
}

// Progress is an outbox line written before the final one: "pending" while a
// request waits for approval, "started" when its command begins. An id that
// has a "started" line is never run again, whatever happens next.
type Progress struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	OutputFile string `json:"output_file,omitempty"` // live output, relative to the pmq directory
	Time       string `json:"time"`
}

// Result is the final outbox line for an id. The same JSON is written to
// jobs/<name>.json.
type Result struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	Exit        int    `json:"exit"` // -1 when there is no exit code (killed, never started)
	DurationMS  int64  `json:"duration_ms"`
	Output      string `json:"output"`                 // stdout and stderr combined, valid UTF-8, bounded
	Truncated   bool   `json:"truncated"`              // Output is a head and a tail of the full output
	OutputBytes int64  `json:"output_bytes,omitempty"` // size of the full output
	OutputFile  string `json:"output_file,omitempty"`  // full output, relative to the pmq directory
	Time        string `json:"time"`                   // RFC 3339, UTC; when the line was written
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

var safeName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// jobFileName maps a request id, which may be any string, to a file name that
// is safe on every platform. Simple lower-case ids are used as they are, so a
// caller can predict the name. Anything else (upper case, which would collide
// on case-insensitive file systems; separators; "..", reserved Windows names)
// becomes "_h_" plus a hash. A plain name never starts with "_", so the two
// forms cannot collide.
func jobFileName(id string) string {
	if safeName.MatchString(id) && !strings.HasSuffix(id, ".") && !reservedWindowsName(id) {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "_h_" + hex.EncodeToString(sum[:16])
}

func reservedWindowsName(name string) bool {
	base, _, _ := strings.Cut(name, ".")
	switch base {
	case "con", "prn", "aux", "nul":
		return true
	}
	if len(base) == 4 && (strings.HasPrefix(base, "com") || strings.HasPrefix(base, "lpt")) {
		return base[3] >= '0' && base[3] <= '9'
	}
	return false
}

// JobInfo describes one request to an observer such as the TUI.
type JobInfo struct {
	ID         string
	Cmd        string // "" for a request recorded by an earlier daemon until the inbox is read
	Kind       string // "cmd", "cancel" or "clean"
	Status     string // statusQueued or a status from the outbox
	Bg         bool
	Name       string // base name of its files under jobs/
	Start      time.Time
	End        time.Time
	Exit       int
	DurationMS int64
}

// DaemonState is the part of the daemon's state an observer can change.
type DaemonState struct {
	Approve bool // new commands wait for approval
	Paused  bool // nothing new is started
	Epoch   int  // number of cleans so far
}

// Event is sent to Config.OnEvent from the daemon's goroutine.
type Event struct {
	Kind  string // "job", "state" or "clean"
	Job   JobInfo
	State DaemonState
}

// Action is a command from the operator, sent on Config.Actions.
type Action struct {
	Kind  string // "cancel", "approve", "reject", "approve_mode", "pause", "clean"
	ID    string // for cancel, approve, reject
	On    bool   // for approve_mode, pause
	Force bool   // for clean
	Purge bool   // for clean
}
