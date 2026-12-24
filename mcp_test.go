package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type bot struct {
	*client
	token string
}

func (c *client) bot(name, home string, readOnly bool) *bot {
	c.t.Helper()
	token := c.create(accountView{Name: name, Service: true, Home: home, ReadOnly: readOnly})
	return &bot{&client{t: c.t, s: c.s, url: c.url, dir: c.dir}, token}
}

type rpcResult struct {
	Result map[string]any
	Error  *rpcError
}

func (b *bot) rpc(code int, body string, headers ...string) (out rpcResult) {
	b.t.Helper()
	text := b.want(code, "POST", "/mcp", body, append(headers, "Authorization", "Bearer "+b.token)...)
	json.Unmarshal([]byte(text), &out)
	return
}

// call runs a tool the way a handshake-era client does.
func (b *bot) call(tool string, args object) (text string, failed bool) {
	b.t.Helper()
	out := b.rpc(200, toJSON(object{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": object{"name": tool, "arguments": args}}))
	if out.Error != nil {
		return out.Error.Message, true
	}
	failed, _ = out.Result["isError"].(bool)
	return out.Result["content"].([]any)[0].(map[string]any)["text"].(string), failed
}

func (b *bot) ok(tool string, args object) string {
	b.t.Helper()
	text, failed := b.call(tool, args)
	if failed {
		b.t.Fatalf("%s %v: %s", tool, args, text)
	}
	return text
}

func (b *bot) refused(tool string, args object) {
	b.t.Helper()
	if text, failed := b.call(tool, args); !failed {
		b.t.Fatalf("%s %v was allowed: %s", tool, args, text)
	}
}

func TestMCPLegacy(t *testing.T) {
	b := setup(t).bot("bot", "", false)
	out := b.rpc(200, `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	if out.Result["protocolVersion"] != "2025-06-18" {
		t.Fatalf("got %v", out)
	}
	out = b.rpc(200, `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`)
	if out.Result["protocolVersion"] != "2025-11-25" {
		t.Fatalf("got %v", out)
	}
	b.rpc(202, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	b.rpc(200, `{"jsonrpc":"2.0","id":"x","method":"ping"}`, "MCP-Protocol-Version", "2025-06-18")
	b.rpc(400, `{`)
	b.rpc(400, `[]`)
	b.want(405, "GET", "/mcp", "")
	b.want(405, "DELETE", "/mcp", "")
}

func TestMCPModern(t *testing.T) {
	b := setup(t).bot("bot", "", false)
	body := func(method, version, extra string) string {
		return `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":{` + extra +
			`"_meta":{"io.modelcontextprotocol/protocolVersion":"` + version + `"}}}`
	}
	v := []string{"MCP-Protocol-Version", mcpModern}
	out := b.rpc(200, body("server/discover", mcpModern, ""), append(v, "Mcp-Method", "server/discover")...)
	if out.Result["resultType"] != "complete" || out.Result["supportedVersions"] == nil {
		t.Fatalf("got %v", out)
	}
	call := body("tools/call", mcpModern, `"name":"list_files",`)
	out = b.rpc(200, call, append(v, "Mcp-Method", "tools/call", "Mcp-Name", "list_files")...)
	if out.Result["isError"] != false {
		t.Fatalf("got %v", out)
	}
	b.rpc(200, call, append(v, "Mcp-Method", "tools/call", "Mcp-Name", "=?base64?bGlzdF9maWxlcw==?=")...)

	for name, c := range map[string]struct {
		status, code int
		body         string
		headers      []string
	}{
		"wrong name":     {400, -32020, call, append(v, "Mcp-Method", "tools/call", "Mcp-Name", "move")},
		"no method":      {400, -32020, call, v},
		"no version":     {400, -32020, call, nil},
		"no meta":        {400, -32020, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, append(v, "Mcp-Method", "tools/list")},
		"future version": {400, -32022, body("tools/list", "2099-01-01", ""), []string{"MCP-Protocol-Version", "2099-01-01"}},
		"unknown method": {404, -32601, body("ping", mcpModern, ""), append(v, "Mcp-Method", "ping")},
	} {
		if out := b.rpc(c.status, c.body, c.headers...); out.Error == nil || out.Error.Code != c.code {
			t.Errorf("%s: got %+v", name, out)
		}
	}
}

func TestMCPTools(t *testing.T) {
	c := setup(t)
	b := c.bot("bot", "ai", false)
	c.put("secret.txt", "secret")

	b.ok("create_folder", object{"path": "筆記"})
	b.ok("write_file", object{"path": "筆記/a.md", "content": "一二三"})
	b.refused("write_file", object{"path": "筆記/a.md", "content": "x"})
	b.ok("write_file", object{"path": "筆記/a.md", "content": "一二三四", "overwrite": true})
	b.ok("move", object{"from": "筆記/a.md", "to": "筆記/B.md"})
	if got := b.ok("search_files", object{"query": "b.MD"}); !strings.Contains(got, `"筆記/B.md"`) {
		t.Fatalf("got %s", got)
	}
	b.ok("list_files", nil)
	b.ok("storage_info", nil)

	// Reading in parts never cuts a character.
	got := b.ok("read_file", object{"path": "筆記/B.md", "limit": 4})
	if !strings.HasPrefix(got, "一\n") || !strings.Contains(got, "offset 3]") {
		t.Fatalf("got %q", got)
	}
	if got := b.ok("read_file", object{"path": "筆記/B.md", "offset": 3}); got != "二三四" {
		t.Fatalf("got %q", got)
	}
	c.put("ai/bin", "a\x00b")
	b.refused("read_file", object{"path": "bin"})

	b.refused("read_file", object{"path": "../secret.txt"})
	os.Symlink("../secret.txt", filepath.Join(c.dir, "ai/link"))
	b.refused("read_file", object{"path": "link"})
	b.refused("delete", object{"path": "筆記"})
	b.refused("read_file", nil)
	b.refused("read_file", object{"path": 5})
	b.refused("write_file", object{"path": "x", "content": "x", "overwrte": true})
}

func TestMCPReadOnly(t *testing.T) {
	c := setup(t)
	b := c.bot("bot", "", true)
	c.put("a", "x")
	b.ok("read_file", object{"path": "a"})
	b.refused("write_file", object{"path": "b", "content": "x"})
	b.refused("move", object{"from": "a", "to": "b"})
	b.refused("create_folder", object{"path": "d"})
	out := b.rpc(200, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if n := len(out.Result["tools"].([]any)); n != 4 {
		t.Fatalf("%d tools offered", n)
	}
}
