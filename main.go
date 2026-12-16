// pmq runs shell commands requested through a JSONL file and appends their
// results to another. See README.md, or run `pmq docs`.
package main

import (
	"context"
	_ "embed"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

// docs is the complete documentation, printed by `pmq docs`.
//
//go:embed README.md
var docs string

// helperScript is written to <dir>/pmq.sh by the daemon.
//
//go:embed pmq.sh
var helperScript []byte

const usage = `pmq runs commands on this machine for a sandbox that can only touch files.

usage:
  pmq [flags]                  serve the folder: a TUI in a terminal, plain logs otherwise
  pmq run [flags] COMMAND      queue COMMAND, wait, print its output, exit with its code
  pmq start [flags] COMMAND    start COMMAND in the background and print its id
  pmq wait ID                  wait for ID, print its output, exit with its code
  pmq logs [-f] ID             print the output of ID so far
  pmq cancel ID                stop ID, running or queued
  pmq ps [-a]                  list requests and their state
  pmq status [-json]           show whether the daemon is alive and what it is doing
  pmq clean [-force] [-purge]  archive the queue and start fresh
  pmq mcp                      serve these as tools to an AI assistant (MCP over stdio)
  pmq docs                     print the complete documentation (markdown)
  pmq version

Every command takes -dir (default .pmq). 'pmq COMMAND -h' lists its flags.

flags for serving:
`

func main() {
	args := os.Args[1:]
	name := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name, args = args[0], args[1:]
	}
	switch name {
	case "", "serve":
		os.Exit(serve(args))
	case "run", "start":
		os.Exit(cmdRun(name, args, os.Stdout, os.Stderr))
	case "wait":
		os.Exit(cmdWait(args, os.Stdout, os.Stderr))
	case "logs":
		os.Exit(cmdLogs(args, os.Stdout, os.Stderr))
	case "cancel":
		os.Exit(cmdCancel(args, os.Stdout, os.Stderr))
	case "ps":
		os.Exit(cmdPs(args, os.Stdout, os.Stderr))
	case "status":
		os.Exit(cmdStatus(args, os.Stdout, os.Stderr))
	case "clean":
		os.Exit(cmdClean(args, os.Stdout, os.Stderr))
	case "mcp":
		os.Exit(cmdMCP(args, os.Stdin, os.Stdout, os.Stderr))
	case "docs":
		fmt.Print(docs)
	case "version":
		fmt.Println("pmq", version)
	case "help":
		serve([]string{"-h"})
	default:
		fmt.Fprintf(os.Stderr, "pmq: unknown command %q\n\n", name)
		serve([]string{"-h"})
		os.Exit(2)
	}
}

// serve runs the daemon in the foreground until Ctrl-C.
func serve(args []string) int {
	fs := flag.NewFlagSet("pmq", flag.ContinueOnError)
	dir := fs.String("dir", ".pmq", "folder holding inbox.jsonl, outbox.jsonl and everything else")
	timeout := fs.Duration("timeout", 5*time.Minute, "time limit per command")
	maxTimeout := fs.Duration("max-timeout", 0, "most a request may ask for with \"timeout\" (0 = no bound)")
	shell := fs.String("shell", "", "sh, bash, powershell, pwsh or cmd (default: sh; on Windows, powershell)")
	jobs := fs.Int("jobs", 4, "background commands that may run at once")
	approve := fs.Bool("approve", false, "ask before running each command")
	allow := fs.String("allow", "", "comma-separated command prefixes that need no approval, e.g. \"go test,git status\"")
	maxOutput := fs.Int("max-output", 64<<10, "bytes of output kept in a result line")
	maxLog := fs.Int64("max-log", 256<<20, "bytes of output kept in a command's output file")
	poll := fs.Duration("poll", 250*time.Millisecond, "how often to look at the inbox")
	noTUI := fs.Bool("no-tui", false, "print logs instead of showing the TUI")
	logFormat := fs.String("log-format", "auto", "terminal log format without the TUI: auto, pretty or json")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), usage)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	switch {
	case fs.NArg() > 0:
		fmt.Fprintf(os.Stderr, "pmq: unexpected argument %q\n", fs.Arg(0))
		return 2
	case *timeout <= 0 || *poll <= 0 || *jobs <= 0 || *maxOutput <= 0 || *maxLog <= 0:
		fmt.Fprintln(os.Stderr, "pmq: -timeout, -poll, -jobs, -max-output and -max-log must be positive")
		return 2
	case *shell != "" && !validShell(*shell):
		fmt.Fprintf(os.Stderr, "pmq: unknown -shell %q: want sh, bash, powershell, pwsh or cmd\n", *shell)
		return 2
	}

	actions := make(chan Action, 16)
	cfg := Config{
		Dir:        *dir,
		Shell:      *shell,
		Timeout:    *timeout,
		MaxTimeout: *maxTimeout,
		Poll:       *poll,
		MaxOutput:  *maxOutput,
		MaxLog:     *maxLog,
		Jobs:       *jobs,
		Approve:    *approve,
		Actions:    actions,
	}
	if *allow != "" {
		cfg.Allow = strings.Split(*allow, ",")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if !*noTUI && isTerminal(os.Stdout) && isTerminal(os.Stdin) {
		return serveTUI(ctx, cfg, actions)
	}

	console, err := consoleHandler(os.Stderr, *logFormat)
	if err != nil {
		fmt.Fprintln(os.Stderr, "pmq:", err)
		return 2
	}
	logger, logFile, err := newLogger(*dir, console)
	if err != nil {
		fmt.Fprintln(os.Stderr, "pmq:", err)
		return 1
	}
	defer logFile.Close()
	cfg.Log = logger
	if *approve {
		cfg.OnEvent = approveOnTerminal(os.Stdin, os.Stderr, actions)
	}
	if err := Run(ctx, cfg); err != nil {
		logger.Error("daemon_stop", "reason", err.Error())
		return 1
	}
	return 0
}

// approveOnTerminal asks about each pending command on the terminal and
// sends the answer to the daemon. It is the approval prompt without the TUI.
func approveOnTerminal(in io.Reader, out io.Writer, actions chan<- Action) func(Event) {
	pending := make(chan JobInfo, 256)
	go func() {
		buf := make([]byte, 256)
		for j := range pending {
			fmt.Fprintf(out, "\napprove %q?  %s\n[y/N] ", j.ID, j.Cmd)
			n, err := in.Read(buf)
			answer := strings.ToLower(strings.TrimSpace(string(buf[:n])))
			kind := "reject"
			if err == nil && (answer == "y" || answer == "yes") {
				kind = "approve"
			}
			actions <- Action{Kind: kind, ID: j.ID}
		}
	}()
	asked := map[string]bool{}
	return func(e Event) {
		if e.Kind == "clean" {
			asked = map[string]bool{}
		}
		if e.Kind == "job" && e.Job.Status == statusPending && !asked[e.Job.ID] {
			asked[e.Job.ID] = true
			select {
			case pending <- e.Job:
			default: // too many waiting; the rest stay pending
			}
		}
	}
}
