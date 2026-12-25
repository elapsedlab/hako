package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"path"
	"slices"
	"strings"
	"unicode/utf8"
)

// MCP over Streamable HTTP. Revision 2026-07-28 dropped the initialize
// handshake and puts the version into every request; older clients still use
// the handshake. Neither needs any state here, so both are served.
const mcpModern = "2026-07-28"

var mcpVersions = []string{mcpModern, "2025-11-25", "2025-06-18", "2025-03-26"}

const (
	mcpMaxBody     = 12 << 20
	mcpReadDefault = 32 << 10
	mcpReadMax     = 256 << 10
	mcpMaxMatches  = 100
	mcpHelp        = "Files on the user's hako server. Paths are relative to the folder this account may use, separated by '/'."
)

type rpcRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		ProtocolVersion string          `json:"protocolVersion"`
		Name            string          `json:"name"`
		Arguments       json.RawMessage `json:"arguments"`
		Meta            map[string]any  `json:"_meta"`
	} `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type object = map[string]any

func rpcReply(w http.ResponseWriter, status int, id json.RawMessage, result any, e *rpcError) {
	msg := object{"jsonrpc": "2.0", "id": id}
	if id == nil {
		msg["id"] = nil
	}
	if e != nil {
		msg["error"] = e
	} else {
		msg["result"] = result
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(msg)
}

func (s *server) mcp(w http.ResponseWriter, r *http.Request, a *access) {
	if !a.Service {
		http.Error(w, "MCP needs a service account token", http.StatusForbidden)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, mcpMaxBody))
	if err != nil {
		http.Error(w, "request too large or incomplete", http.StatusBadRequest)
		return
	}
	var req rpcRequest
	if !json.Valid(body) {
		rpcReply(w, http.StatusBadRequest, nil, nil, &rpcError{Code: -32700, Message: "Parse error"})
		return
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Method == "" {
		rpcReply(w, http.StatusBadRequest, nil, nil, &rpcError{Code: -32600, Message: "Invalid request"})
		return
	}
	if req.ID == nil { // a notification; none matter here
		w.WriteHeader(http.StatusAccepted)
		return
	}

	header := r.Header.Get("MCP-Protocol-Version")
	requested, _ := req.Params.Meta["io.modelcontextprotocol/protocolVersion"].(string)
	modern := requested != "" || header >= mcpModern
	if modern {
		if e := checkModern(r, &req, header, requested); e != nil {
			rpcReply(w, http.StatusBadRequest, req.ID, nil, e)
			return
		}
	}

	info := object{"name": "hako", "version": version}
	caps := object{"tools": object{}}
	var result object
	switch {
	case modern && req.Method == "server/discover":
		result = object{
			"supportedVersions": mcpVersions, "capabilities": caps, "instructions": mcpHelp,
			"ttlMs": 3600000, "cacheScope": "private",
			"_meta": object{"io.modelcontextprotocol/serverInfo": info},
		}
	case !modern && req.Method == "initialize":
		v := req.Params.ProtocolVersion
		if !slices.Contains(mcpVersions[1:], v) {
			v = mcpVersions[1]
		}
		result = object{"protocolVersion": v, "capabilities": caps, "serverInfo": info, "instructions": mcpHelp}
	case !modern && req.Method == "ping":
		result = object{}
	case req.Method == "tools/list":
		list := []object{}
		for _, t := range mcpTools {
			if !t.writes || !a.store.readOnly {
				list = append(list, t.describe())
			}
		}
		result = object{"tools": list}
		if modern {
			result["ttlMs"], result["cacheScope"] = 60000, "private"
		}
	case req.Method == "tools/call":
		i := slices.IndexFunc(mcpTools, func(t mcpTool) bool { return t.name == req.Params.Name })
		if i < 0 || (mcpTools[i].writes && a.store.readOnly) {
			log.Printf("mcp account=%s tool=%q refused", a.Name, req.Params.Name)
			if i >= 0 {
				// The store refuses the change, which records the attempt.
				s.callTool(r, a, &mcpTools[i], req.Params.Arguments)
			}
			rpcReply(w, http.StatusOK, req.ID, nil, &rpcError{Code: -32602, Message: "Unknown tool: " + req.Params.Name})
			return
		}
		text, err := s.callTool(r, a, &mcpTools[i], req.Params.Arguments)
		if err != nil {
			text = err.Error()
		}
		result = object{"content": []object{{"type": "text", "text": text}}, "isError": err != nil}
	default:
		status := http.StatusOK
		if modern {
			status = http.StatusNotFound
		}
		rpcReply(w, status, req.ID, nil, &rpcError{Code: -32601, Message: "Method not found"})
		return
	}
	if modern {
		result["resultType"] = "complete"
	}
	rpcReply(w, http.StatusOK, req.ID, result, nil)
}

// checkModern applies the header checks that revision 2026-07-28 requires.
func checkModern(r *http.Request, req *rpcRequest, header, version string) *rpcError {
	name := r.Header.Get("Mcp-Name")
	if enc, ok := strings.CutPrefix(name, "=?base64?"); ok {
		if enc, ok = strings.CutSuffix(enc, "?="); ok {
			b, err := base64.StdEncoding.DecodeString(enc)
			if err != nil {
				return &rpcError{Code: -32020, Message: "Header mismatch: malformed Mcp-Name"}
			}
			name = string(b)
		}
	}
	switch {
	case header == "" || header != version:
		return &rpcError{Code: -32020, Message: "Header mismatch: MCP-Protocol-Version"}
	case version != mcpModern:
		return &rpcError{Code: -32022, Message: "Unsupported protocol version",
			Data: object{"supported": mcpVersions, "requested": version}}
	case r.Header.Get("Mcp-Method") != req.Method:
		return &rpcError{Code: -32020, Message: "Header mismatch: Mcp-Method"}
	case req.Method == "tools/call" && name != req.Params.Name:
		return &rpcError{Code: -32020, Message: "Header mismatch: Mcp-Name"}
	}
	return nil
}

// --- tools ---

type mcpArgs struct {
	Path      string `json:"path"`
	Offset    int64  `json:"offset"`
	Limit     int64  `json:"limit"`
	Query     string `json:"query"`
	Content   string `json:"content"`
	Overwrite bool   `json:"overwrite"`
	From      string `json:"from"`
	To        string `json:"to"`
}

type mcpTool struct {
	name, desc string
	writes     bool
	props      object
	required   []string
	run        func(s *server, r *http.Request, a *access, in *mcpArgs) (string, error)
}

func prop(typ, desc string) object { return object{"type": typ, "description": desc} }

func (t *mcpTool) describe() object {
	schema := object{"type": "object", "properties": t.props, "additionalProperties": false}
	if len(t.required) > 0 {
		schema["required"] = t.required
	}
	return object{"name": t.name, "description": t.desc, "inputSchema": schema,
		"annotations": object{"readOnlyHint": !t.writes, "destructiveHint": t.name == "write_file", "openWorldHint": false}}
}

// There is deliberately no tool for deleting: hako has no trash.
var mcpTools = []mcpTool{
	{
		name: "list_files", desc: "List the files and folders in a folder. mtime is Unix milliseconds.",
		props: object{"path": prop("string", "Folder; leave out for the top folder")},
		run: func(_ *server, _ *http.Request, a *access, in *mcpArgs) (string, error) {
			entries, err := a.store.list(in.Path)
			return toJSON(entries), err
		},
	},
	{
		name: "search_files", desc: "Find files and folders whose name contains the query, ignoring case. Does not search file contents.",
		props:    object{"query": prop("string", "Part of a name"), "path": prop("string", "Folder to search in; leave out for all")},
		required: []string{"query"}, run: mcpSearch,
	},
	{
		name: "read_file", desc: "Read a text file such as .txt, .md or .csv, or the text of a Word .docx or PDF file. Long files come in parts: continue with the offset given at the end.",
		props: object{"path": prop("string", "File to read"),
			"offset": prop("integer", "Byte of the text to start at, default 0"),
			"limit":  prop("integer", fmt.Sprintf("Most bytes to return, default %d, at most %d", mcpReadDefault, mcpReadMax))},
		required: []string{"path"}, run: mcpRead,
	},
	{
		name: "storage_info", desc: "Disk size, free space, and the number and total size of files, in bytes.",
		props: object{},
		run: func(s *server, r *http.Request, a *access, _ *mcpArgs) (string, error) {
			u, err := s.usage(r.Context(), a)
			return toJSON(u), err
		},
	},
	{
		name: "write_file", desc: "Create a text file. Fails if it exists, unless overwrite is true; the old content is then lost for good.", writes: true,
		props: object{"path": prop("string", "File to write"), "content": prop("string", "Full content"),
			"overwrite": prop("boolean", "Replace an existing file, default false")},
		required: []string{"path", "content"},
		run: func(s *server, r *http.Request, a *access, in *mcpArgs) (string, error) {
			return "written", s.writeFile(r, a, in.Path, strings.NewReader(in.Content), in.Overwrite)
		},
	},
	{
		name: "create_folder", desc: "Create a folder. Its parent must exist.", writes: true,
		props: object{"path": prop("string", "Folder to create")}, required: []string{"path"},
		run: func(s *server, r *http.Request, a *access, in *mcpArgs) (string, error) {
			return "created", s.makeFolder(r, a, in.Path)
		},
	},
	{
		name: "move", desc: "Move or rename a file or folder. Never replaces an existing one.", writes: true,
		props:    object{"from": prop("string", "Current path"), "to": prop("string", "New full path, including the name")},
		required: []string{"from", "to"},
		run: func(s *server, r *http.Request, a *access, in *mcpArgs) (string, error) {
			return "moved", s.moveFile(r, a, in.From, in.To)
		},
	},
}

func toJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return err.Error()
	}
	return string(b)
}

func (s *server) callTool(r *http.Request, a *access, t *mcpTool, raw json.RawMessage) (string, error) {
	in, err := parseArgs(t, raw)
	var text string
	if err == nil {
		if text, err = t.run(s, r, a, in); err != nil {
			err = errors.New(message(err)) // no server paths or system details
		}
	}
	outcome := "ok"
	if err != nil {
		outcome = err.Error()
	}
	log.Printf("mcp account=%s tool=%s path=%q from=%q to=%q: %s", a.Name, t.name, in.Path, in.From, in.To, outcome)
	return text, err
}

func parseArgs(t *mcpTool, raw json.RawMessage) (*mcpArgs, error) {
	in := &mcpArgs{}
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	var given map[string]json.RawMessage
	if err := json.Unmarshal(raw, &given); err != nil {
		return in, errors.New("arguments must be an object")
	}
	for k := range given {
		if _, ok := t.props[k]; !ok {
			return in, fmt.Errorf("unknown argument %q", k)
		}
	}
	for _, k := range t.required {
		if v, ok := given[k]; !ok || string(v) == "null" {
			return in, fmt.Errorf("missing argument %q", k)
		}
	}
	if err := json.Unmarshal(raw, in); err != nil {
		return in, errors.New("an argument has the wrong type")
	}
	return in, nil
}

func mcpRead(s *server, r *http.Request, a *access, in *mcpArgs) (string, error) {
	f, info, err := a.store.open(in.Path)
	s.audit.addRead(newEvent(r, a, "file.view", a.fullPath(in.Path), err), in.Offset > 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	limit := in.Limit
	if limit <= 0 {
		limit = mcpReadDefault
	}
	limit = max(min(limit, mcpReadMax), utf8.UTFMax)
	offset := max(in.Offset, 0)
	var src io.ReaderAt = f
	size := info.Size()
	if doc, ok, err := documentText(r.Context(), in.Path, f, size); err != nil {
		return "", err
	} else if ok {
		src, size = bytes.NewReader(doc), int64(len(doc))
	}
	b, err := io.ReadAll(io.NewSectionReader(src, offset, limit))
	if err != nil {
		return "", err
	}
	if bytes.IndexByte(b, 0) >= 0 {
		if strings.EqualFold(path.Ext(in.Path), ".doc") {
			return "", errOldWord
		}
		return "", errBinary
	}
	end := offset + int64(len(b))
	if end < size {
		// Do not cut a character in half.
		for i := 1; i < utf8.UTFMax && i <= len(b); i++ {
			if c := b[len(b)-i]; utf8.RuneStart(c) {
				if !utf8.FullRune(b[len(b)-i:]) {
					b = b[:len(b)-i]
					end -= int64(i)
				}
				break
			}
		}
	}
	text := strings.ToValidUTF8(string(b), "\uFFFD")
	if end < size {
		text += fmt.Sprintf("\n\n[hako: %d of %d bytes; continue with offset %d]", end, size, end)
	}
	return text, nil
}

func mcpSearch(_ *server, r *http.Request, a *access, in *mcpArgs) (string, error) {
	ctx := r.Context()
	query := strings.ToLower(in.Query)
	type match struct {
		Path string `json:"path"`
		Dir  bool   `json:"dir"`
	}
	out := struct {
		Matches   []match `json:"matches"`
		Truncated bool    `json:"truncated"`
	}{Matches: []match{}}
	top := clean(in.Path)
	err := fs.WalkDir(a.store.root.FS(), top, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if p == top {
				return err
			}
			return nil
		}
		if p != top && strings.Contains(strings.ToLower(path.Base(p)), query) {
			if len(out.Matches) == mcpMaxMatches {
				out.Truncated = true
				return fs.SkipAll
			}
			out.Matches = append(out.Matches, match{p, d.IsDir()})
		}
		return nil
	})
	return toJSON(out), err
}
