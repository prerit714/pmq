package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// mcp sends one request to a fresh server and returns the decoded answer.
func (b *bus) mcp(method string, params any) map[string]any {
	b.t.Helper()
	p, _ := json.Marshal(params)
	in := fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":%q,"params":%s}`+"\n", method, p)
	var out bytes.Buffer
	if err := serveMCP(client{b.dir}, strings.NewReader(in), &out); err != nil {
		b.t.Fatal(err)
	}
	var resp map[string]any
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		b.t.Fatalf("answer to %s is not one JSON object: %q", method, out.String())
	}
	if resp["jsonrpc"] != "2.0" || resp["id"] != float64(7) {
		b.t.Fatalf("answer to %s: %v", method, resp)
	}
	return resp
}

// tool calls a tool and returns its text and whether it reported an error.
func (b *bus) tool(name string, args map[string]any) (string, bool) {
	b.t.Helper()
	resp := b.mcp("tools/call", map[string]any{"name": name, "arguments": args})
	res, ok := resp["result"].(map[string]any)
	if !ok {
		b.t.Fatalf("%s: %v", name, resp)
	}
	content := res["content"].([]any)[0].(map[string]any)
	if content["type"] != "text" {
		b.t.Fatalf("%s: content %v", name, content)
	}
	return content["text"].(string), res["isError"].(bool)
}

func TestMCPHandshake(t *testing.T) {
	b := newBus(t)
	init := b.mcp("initialize", map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}})["result"].(map[string]any)
	if init["protocolVersion"] != "2025-03-26" || init["serverInfo"].(map[string]any)["name"] != "pmq" || init["capabilities"].(map[string]any)["tools"] == nil {
		t.Fatalf("initialize: %v", init)
	}
	tools := b.mcp("tools/list", map[string]any{})["result"].(map[string]any)["tools"].([]any)
	var names []string
	for _, tl := range tools {
		tool := tl.(map[string]any)
		names = append(names, tool["name"].(string))
		sch := tool["inputSchema"].(map[string]any)
		if sch["type"] != "object" || sch["properties"] == nil || tool["description"] == "" {
			t.Errorf("tool %v has a bad schema", tool["name"])
		}
	}
	if got := strings.Join(names, " "); got != "run start wait output cancel status clean" {
		t.Fatalf("tools: %s", got)
	}
	if e := b.mcp("nope", map[string]any{})["error"].(map[string]any); e["code"] != float64(-32601) {
		t.Fatalf("unknown method: %v", e)
	}
	if r := b.mcp("ping", map[string]any{})["result"]; r == nil {
		t.Fatal("ping has no result")
	}

	// Notifications get no answer; a bad line gets a parse error.
	var out bytes.Buffer
	serveMCP(client{b.dir}, strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n\nnot json\n"), &out)
	if got := strings.TrimSpace(out.String()); !strings.Contains(got, `"code":-32700`) || strings.Count(got, "\n") != 0 {
		t.Fatalf("answers: %q", got)
	}
}

func TestMCPTools(t *testing.T) {
	b := newBus(t)
	if text, isErr := b.tool("run", map[string]any{"command": "echo hi"}); !isErr || !strings.Contains(text, "not running") {
		t.Fatalf("run without a daemon: %q %v", text, isErr)
	}
	b.start()
	b.settle()

	text, isErr := b.tool("run", map[string]any{"command": "echo hello; echo $PMQ_X", "env": map[string]string{"PMQ_X": "from env"}})
	if isErr || !strings.HasPrefix(text, "hello\nfrom env\n[m-") || !strings.Contains(text, ": done, ") {
		t.Fatalf("run: %q %v", text, isErr)
	}
	text, isErr = b.tool("run", map[string]any{"command": "echo bye; exit 3"})
	if !isErr || !strings.HasPrefix(text, "bye\n") || !strings.Contains(text, ": failed, exit 3, ") {
		t.Fatalf("failing run: %q %v", text, isErr)
	}
	text, _ = b.tool("run", map[string]any{"command": "head -c 5000 /dev/zero | tr '\\0' x", "max_output": 300})
	if !strings.Contains(text, "output cut from 5000 bytes") {
		t.Fatalf("long run: %q", text)
	}
	if text, isErr := b.tool("run", map[string]any{}); !isErr || !strings.Contains(text, `"command" is required`) {
		t.Fatalf("run without a command: %q %v", text, isErr)
	}

	// A command that outlives the wait is handed back by id.
	text, isErr = b.tool("run", map[string]any{"command": "echo slow; sleep 60", "wait_seconds": 1})
	if isErr || !strings.Contains(text, "still running after 1s") {
		t.Fatalf("slow run: %q %v", text, isErr)
	}
	id := text[1:strings.Index(text, ":")]
	if text, isErr := b.tool("output", map[string]any{"id": id}); isErr || text != "slow\n["+id+": still running]" {
		t.Fatalf("output: %q %v", text, isErr)
	}
	if text, isErr := b.tool("cancel", map[string]any{"id": id}); isErr || !strings.Contains(text, "cancelling") {
		t.Fatalf("cancel: %q %v", text, isErr)
	}
	if text, isErr := b.tool("wait", map[string]any{"id": id}); !isErr || !strings.Contains(text, ": cancelled, ") {
		t.Fatalf("wait: %q %v", text, isErr)
	}

	text, isErr = b.tool("start", map[string]any{"command": "sleep 60"})
	if isErr || !strings.Contains(text, "started in the background") {
		t.Fatalf("start: %q %v", text, isErr)
	}
	bg := text[1:strings.Index(text, ":")]
	b.wait(bg, statusStarted)
	b.settle()
	text, isErr = b.tool("status", nil)
	if isErr || !strings.Contains(text, "shell sh") || !strings.Contains(text, bg+"  started  sleep 60") || !strings.Contains(text, "failed  echo bye; exit 3") {
		t.Fatalf("status: %q %v", text, isErr)
	}

	if text, isErr := b.tool("clean", nil); !isErr || !strings.Contains(text, "not cleaned: 1 running") {
		t.Fatalf("clean while busy: %q %v", text, isErr)
	}
	if text, isErr := b.tool("clean", map[string]any{"force": true}); isErr || !strings.Contains(text, "cleaned; epoch 1") {
		t.Fatalf("forced clean: %q %v", text, isErr)
	}
	if text, isErr := b.tool("nope", nil); !isErr || !strings.Contains(text, "unknown tool") {
		t.Fatalf("unknown tool: %q %v", text, isErr)
	}
}
