// `pmq mcp`: the client commands as tools for an AI assistant, speaking the
// Model Context Protocol (JSON-RPC 2.0, one message per line) on stdin and
// stdout. Like every client it only reads the daemon's files and appends to
// the inbox, so it works from inside a sandbox that shares the folder.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"
)

type rpcRequest struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func schema(required []string, props map[string]any) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{"type": "object", "properties": props, "required": required}
}

func prop(typ, desc string) map[string]any {
	return map[string]any{"type": typ, "description": desc}
}

// The options a command can take, shared by run and start.
func commandProps() map[string]any {
	return map[string]any{
		"command":    prop("string", "Shell command to run on the host, in the host's shell (see the status tool)."),
		"timeout":    prop("string", "Time limit such as \"90s\" or \"10m\". Default: the daemon's."),
		"cwd":        prop("string", "Working directory on the host, absolute or relative to the daemon's."),
		"shell":      prop("string", "sh, bash, powershell, pwsh or cmd. Default: the daemon's."),
		"stdin":      prop("string", "Text for the command's standard input."),
		"max_output": prop("integer", "Bytes of output to return; longer output is cut to its start and end."),
		"env":        map[string]any{"type": "object", "description": "Extra environment variables.", "additionalProperties": map[string]any{"type": "string"}},
	}
}

var mcpTools = func() []mcpTool {
	run := commandProps()
	run["wait_seconds"] = prop("integer", "How long to wait for the result before returning with the command still running. Default 120.")
	return []mcpTool{
		{"run", "Run a command on the host and return its output and exit status. Commands run one at a time, in order. If it is still running after wait_seconds, the id is returned; use wait or output with it.", schema([]string{"command"}, run)},
		{"start", "Start a long-running command (a server, a watcher) in the background on the host and return its id at once. Read it with output, stop it with cancel.", schema([]string{"command"}, commandProps())},
		{"wait", "Wait for a command started earlier and return its output and exit status.", schema([]string{"id"}, map[string]any{
			"id":           prop("string", "The command's id."),
			"wait_seconds": prop("integer", "How long to wait. Default 120."),
		})},
		{"output", "Return what a command has written so far, running or finished.", schema([]string{"id"}, map[string]any{
			"id":         prop("string", "The command's id."),
			"tail_bytes": prop("integer", "How much of the end of the output to return. Default 16384."),
		})},
		{"cancel", "Stop a command that is running or waiting. Its whole process tree is killed.", schema([]string{"id"}, map[string]any{
			"id": prop("string", "The command's id."),
		})},
		{"status", "Describe the host (OS, shell, working directory, limits) and list recent commands with their state.", schema(nil, map[string]any{})},
		{"clean", "Archive every request and result and start with an empty queue. Ids can be reused afterwards.", schema(nil, map[string]any{
			"force": prop("boolean", "Also cancel commands that are running or waiting."),
			"purge": prop("boolean", "Delete the old files instead of archiving them."),
		})},
	}
}()

const mcpInstructions = "pmq runs shell commands on the user's host machine, outside your sandbox. " +
	"Call status first to learn the host's OS and shell. Use run for ordinary commands and start for ones that keep running. " +
	"Each command runs with the user's permissions: run only what the task needs."

type mcpArgs struct {
	Command     string            `json:"command"`
	Timeout     string            `json:"timeout"`
	Cwd         string            `json:"cwd"`
	Shell       string            `json:"shell"`
	Stdin       string            `json:"stdin"`
	MaxOutput   int               `json:"max_output"`
	Env         map[string]string `json:"env"`
	WaitSeconds int               `json:"wait_seconds"`
	ID          string            `json:"id"`
	TailBytes   int64             `json:"tail_bytes"`
	Force       bool              `json:"force"`
	Purge       bool              `json:"purge"`
}

// describe renders a result for the model: the output, then one status line.
func describe(r Result) (string, bool) {
	var b strings.Builder
	b.WriteString(r.Output)
	if r.Output != "" && !strings.HasSuffix(r.Output, "\n") {
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "[%s: %s", r.ID, r.Status)
	if r.Status == statusFailed && r.Exit >= 0 {
		fmt.Fprintf(&b, ", exit %d", r.Exit)
	}
	fmt.Fprintf(&b, ", %s", time.Duration(r.DurationMS)*time.Millisecond)
	if r.Truncated {
		fmt.Fprintf(&b, ", output cut from %d bytes; the output tool returns more", r.OutputBytes)
	}
	b.WriteString("]")
	return b.String(), r.Status != statusDone
}

// await waits up to seconds for id and describes where it stands.
func (c client) await(id string, seconds int) (string, bool) {
	if seconds <= 0 {
		seconds = 120
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(seconds)*time.Second)
	defer cancel()
	r, err := c.wait(ctx, id)
	switch {
	case err == nil:
		return describe(r)
	case ctx.Err() != nil:
		return fmt.Sprintf("[%s: still running after %ds; call wait or output with this id, or cancel]", id, seconds), false
	}
	return "pmq: " + err.Error(), true
}

// callTool runs one tool and returns its text and whether it is an error.
func (c client) callTool(name string, a mcpArgs) (string, bool) {
	needID := func() (string, bool) {
		if a.ID == "" {
			return `pmq: "id" is required`, true
		}
		return "", false
	}
	switch name {
	case "run", "start":
		if a.Command == "" {
			return `pmq: "command" is required`, true
		}
		req := Request{ID: newID("m"), Cmd: a.Command, Bg: name == "start", Timeout: a.Timeout, Cwd: a.Cwd, Shell: a.Shell, Stdin: a.Stdin, MaxOutput: a.MaxOutput, Env: a.Env}
		if err := c.submit(req); err != nil {
			return "pmq: " + err.Error(), true
		}
		if name == "start" {
			return fmt.Sprintf("[%s: started in the background; read it with output, stop it with cancel]", req.ID), false
		}
		return c.await(req.ID, a.WaitSeconds)
	case "wait":
		if msg, bad := needID(); bad {
			return msg, true
		}
		return c.await(a.ID, a.WaitSeconds)
	case "output":
		if msg, bad := needID(); bad {
			return msg, true
		}
		if a.TailBytes <= 0 {
			a.TailBytes = 16 << 10
		}
		text, cut, err := readTail(c.outputPath(a.ID), a.TailBytes)
		if err != nil {
			return fmt.Sprintf("pmq: no output for %q", a.ID), true
		}
		state := "still running"
		if r, ok := c.result(a.ID); ok {
			state = r.Status
		}
		if cut {
			text = "[earlier output not shown]\n" + text
		}
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		return text + fmt.Sprintf("[%s: %s]", a.ID, state), false
	case "cancel", "clean":
		req := Request{ID: newID(name), Cancel: a.ID, Force: a.Force, Purge: a.Purge, Clean: name == "clean"}
		if name == "cancel" {
			if msg, bad := needID(); bad {
				return msg, true
			}
		}
		if err := c.submit(req); err != nil {
			return "pmq: " + err.Error(), true
		}
		r, err := c.wait(context.Background(), req.ID)
		if err != nil {
			return "pmq: " + err.Error(), true
		}
		return strings.TrimSpace(r.Output), r.Status != statusDone
	case "status":
		s, ok := readStatus(c.dir)
		if !ok || !s.alive() {
			return "pmq: " + errNoDaemon.Error(), true
		}
		var b strings.Builder
		fmt.Fprintf(&b, "host: %s/%s, shell %s %s\ncwd: %s\n", s.OS, s.Arch, s.Shell, s.ShellVersion, s.Cwd)
		fmt.Fprintf(&b, "limits: default timeout %s, %d bytes of output per result, %d background commands\n", s.DefaultTimeout, s.MaxOutput, s.BgJobs)
		if s.Approve {
			b.WriteString("approval: on; each command waits until the user approves it\n")
		}
		if s.Paused {
			b.WriteString("paused: the user has paused the queue; nothing new starts\n")
		}
		rows := c.list()
		if len(rows) > 15 {
			rows = rows[len(rows)-15:]
		}
		b.WriteString("recent commands:\n")
		for _, l := range rows {
			cmd := strings.Join(strings.Fields(l.Cmd), " ")
			if len(cmd) > 70 {
				cmd = cmd[:67] + "..."
			}
			fmt.Fprintf(&b, "  %s  %s  %s\n", l.ID, l.Status, cmd)
		}
		if len(rows) == 0 {
			b.WriteString("  (none)\n")
		}
		return strings.TrimRight(b.String(), "\n"), false
	}
	return fmt.Sprintf("pmq: unknown tool %q", name), true
}

// serveMCP answers requests from in on out until in ends.
func serveMCP(c client, in io.Reader, out io.Writer) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			enc.Encode(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error"}})
			continue
		}
		if len(req.ID) == 0 {
			continue // a notification: nothing to answer
		}
		resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
		switch req.Method {
		case "initialize":
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			json.Unmarshal(req.Params, &p)
			if p.ProtocolVersion == "" {
				p.ProtocolVersion = "2025-06-18"
			}
			resp.Result = map[string]any{
				"protocolVersion": p.ProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "pmq", "version": version},
				"instructions":    mcpInstructions,
			}
		case "ping":
			resp.Result = map[string]any{}
		case "tools/list":
			resp.Result = map[string]any{"tools": mcpTools}
		case "tools/call":
			var p struct {
				Name      string  `json:"name"`
				Arguments mcpArgs `json:"arguments"`
			}
			if err := json.Unmarshal(req.Params, &p); err != nil {
				resp.Error = &rpcError{-32602, "invalid params: " + err.Error()}
				break
			}
			text, isErr := c.callTool(p.Name, p.Arguments)
			resp.Result = map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": isErr}
		default:
			resp.Error = &rpcError{-32601, "method not found: " + req.Method}
		}
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return sc.Err()
}

func cmdMCP(args []string, in io.Reader, out, errw io.Writer) int {
	fs := flag.NewFlagSet("pmq mcp", flag.ExitOnError)
	dir := fs.String("dir", ".pmq", "the pmq folder")
	fs.Parse(args)
	if err := serveMCP(client{*dir}, in, out); err != nil {
		fmt.Fprintln(errw, "pmq:", err)
		return 1
	}
	return 0
}
