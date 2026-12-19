package mcp

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"mnemo/internal/engine"
)

// ---- a fake MCP server, used both as a child process (the test binary re-run) and behind httptest

type fakeServer struct {
	mu       sync.Mutex
	paged    bool
	hits     []string // methods received
	proto    string
	secret   string // what the "env" tool reports
	exitNext bool   // the "die" tool kills the process
}

func (f *fakeServer) handle(m rpcMsg) *rpcMsg {
	f.mu.Lock()
	f.hits = append(f.hits, m.Method)
	f.mu.Unlock()
	if len(m.ID) == 0 {
		return nil // notification
	}
	r := &rpcMsg{JSONRPC: "2.0", ID: m.ID}
	var p struct {
		Name      string         `json:"name"`
		Cursor    string         `json:"cursor"`
		Arguments map[string]any `json:"arguments"`
	}
	json.Unmarshal(m.Params, &p)
	res := func(v any) { r.Result, _ = json.Marshal(v) }
	switch m.Method {
	case "initialize":
		v := f.proto
		if v == "" {
			v = "2025-06-18"
		}
		res(map[string]any{"protocolVersion": v, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fake"}})
	case "ping":
		res(map[string]any{})
	case "tools/list":
		echo := map[string]any{"name": "echo", "description": "say it back", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}}}
		if f.paged && p.Cursor == "" {
			res(map[string]any{"tools": []any{echo}, "nextCursor": "p2"})
			break
		}
		more := []any{
			map[string]any{"name": "pic", "inputSchema": map[string]any{"type": "object"}},
			map[string]any{"name": "bad.name!", "description": "odd chars", "inputSchema": map[string]any{"type": "object"}},
			map[string]any{"name": "fail", "inputSchema": map[string]any{"type": "object"}},
			map[string]any{"name": "struct", "inputSchema": map[string]any{"type": "object"}},
			map[string]any{"name": "env", "inputSchema": map[string]any{"type": "object"}},
			map[string]any{"name": "die", "inputSchema": map[string]any{"type": "object"}},
		}
		if f.paged {
			res(map[string]any{"tools": more})
		} else {
			res(map[string]any{"tools": append([]any{echo}, more...)})
		}
	case "tools/call":
		switch p.Name {
		case "echo":
			res(map[string]any{"content": []any{map[string]any{"type": "text", "text": fmt.Sprint(p.Arguments["text"])}}})
		case "pic":
			res(map[string]any{"content": []any{
				map[string]any{"type": "text", "text": "here"},
				map[string]any{"type": "image", "data": base64.StdEncoding.EncodeToString([]byte("PNG!")), "mimeType": "image/png"},
				map[string]any{"type": "resource", "resource": map[string]any{"uri": "file:///a", "text": "inline text"}},
				map[string]any{"type": "resource_link", "uri": "file:///b", "name": "B"},
			}})
		case "fail":
			res(map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "no such file"}}})
		case "struct":
			res(map[string]any{"structuredContent": map[string]any{"n": 3}})
		case "env":
			res(map[string]any{"content": []any{map[string]any{"type": "text", "text": "secret=" + os.Getenv("MNEMO_TEST_SECRET") + " mine=" + os.Getenv("MY_VAR")}}})
		case "die":
			f.exitNext = true
		default:
			r.Error = &rpcError{Code: -32602, Message: "unknown tool " + p.Name}
		}
	default:
		r.Error = &rpcError{Code: -32601, Message: "no " + m.Method}
	}
	return r
}

func (f *fakeServer) saw(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, h := range f.hits {
		if h == method {
			n++
		}
	}
	return n
}

// TestMain turns the test binary into a stdio MCP server when asked to.
func TestMain(m *testing.M) {
	if os.Getenv("MNEMO_FAKE_MCP") == "1" {
		runStdioFake(os.Getenv("MNEMO_FAKE_PAGED") == "1")
		return
	}
	os.Exit(m.Run())
}

func runStdioFake(paged bool) {
	f := &fakeServer{paged: paged}
	in := bufio.NewReader(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return
		}
		var m rpcMsg
		if json.Unmarshal(line, &m) != nil {
			continue
		}
		if m.Method == "tools/call" {
			fmt.Fprintln(os.Stdout, "stray log line on stdout") // must be ignored by the client
			fmt.Fprintln(os.Stderr, "a log line on stderr")
		}
		if r := f.handle(m); r != nil {
			if f.exitNext {
				os.Exit(3)
			}
			enc.Encode(r)
		}
	}
}

func stdioProvider(t *testing.T, env map[string]string, paged bool) *Provider {
	t.Helper()
	exe, _ := os.Executable()
	e := map[string]string{"MNEMO_FAKE_MCP": "1"}
	if paged {
		e["MNEMO_FAKE_PAGED"] = "1"
	}
	for k, v := range env {
		e[k] = v
	}
	p := &Provider{srv: Server{Name: "fs", Command: exe, Env: e}, getenv: func(k string) (string, bool) {
		switch k {
		case "PATH":
			return os.Getenv("PATH"), true
		case "MNEMO_TEST_SECRET":
			return "leaked", true // a host secret: must never reach the server
		case "FROM_HOST":
			return "expanded", true
		}
		return "", false
	}, names: map[string]string{}}
	t.Cleanup(func() { p.Close() })
	return p
}

func names(ts []engine.ProviderTool) string {
	var n []string
	for _, t := range ts {
		n = append(n, t.Name)
	}
	return strings.Join(n, ",")
}

func TestStdioListsPagesAndCalls(t *testing.T) {
	p := stdioProvider(t, nil, true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	tools, err := p.Tools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(tools); got != "fs_echo,fs_pic,fs_bad_name_,fs_fail,fs_struct,fs_env,fs_die" {
		t.Fatalf("names (both pages, odd characters replaced, server name in front): %s", got)
	}
	if tools[0].Description != "say it back" || !strings.Contains(string(tools[0].Parameters), "text") {
		t.Fatalf("%+v", tools[0])
	}
	out, err := p.Call(ctx, "fs_echo", json.RawMessage(`{"text":"你好"}`), engine.CallContext{})
	if err != nil || out.Text != "你好" {
		t.Fatalf("%+v %v", out, err)
	}
	out, err = p.Call(ctx, "fs_pic", json.RawMessage(`{}`), engine.CallContext{})
	if err != nil || out.Text != "here\ninline text\n[资源] B file:///b" || len(out.Files) != 1 || out.Files[0].Name != "image-1.png" || string(out.Files[0].Data) != "PNG!" {
		t.Fatalf("%+v %v", out, err)
	}
	out, _ = p.Call(ctx, "fs_fail", json.RawMessage(`{}`), engine.CallContext{})
	if out.Text != "[工具报错] no such file" {
		t.Fatalf("a tool's own failure is a result for the model: %q", out.Text)
	}
	out, _ = p.Call(ctx, "fs_struct", json.RawMessage(`{}`), engine.CallContext{})
	if out.Text != `{"n":3}` {
		t.Fatalf("structured result: %q", out.Text)
	}
	if _, err := p.Call(ctx, "fs_nope", json.RawMessage(`{}`), engine.CallContext{}); err == nil {
		t.Fatal("an unknown tool must be an error")
	}
}

func TestStdioServerSeesOnlyAMinimalEnvironment(t *testing.T) {
	p := stdioProvider(t, map[string]string{"MY_VAR": "${FROM_HOST}"}, false)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := p.Tools(ctx); err != nil {
		t.Fatal(err)
	}
	out, err := p.Call(ctx, "fs_env", json.RawMessage(`{}`), engine.CallContext{})
	if err != nil || out.Text != "secret= mine=expanded" {
		t.Fatalf("host secrets must not leak, configured env must be expanded: %q %v", out.Text, err)
	}
}

func TestStdioReconnectsAfterTheServerDies(t *testing.T) {
	p := stdioProvider(t, nil, false)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := p.Tools(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Call(ctx, "fs_die", json.RawMessage(`{}`), engine.CallContext{}); err == nil {
		t.Fatal("the call that killed the server must fail (and is not retried: it may have had effects)")
	}
	out, err := p.Call(ctx, "fs_echo", json.RawMessage(`{"text":"back"}`), engine.CallContext{})
	if err != nil || out.Text != "back" {
		t.Fatalf("the next call must start a new server: %+v %v", out, err)
	}
}

func TestStdioMissingCommandAndMissingEnvAreReported(t *testing.T) {
	p := &Provider{srv: Server{Name: "x", Command: "/nonexistent/server"}, getenv: os.LookupEnv, names: map[string]string{}}
	if _, err := p.Tools(context.Background()); err == nil || !strings.Contains(err.Error(), "cannot start") {
		t.Fatalf("%v", err)
	}
	p = &Provider{srv: Server{Name: "x", Command: "true", Args: []string{"${NOPE_NOT_SET}"}}, getenv: func(string) (string, bool) { return "", false }, names: map[string]string{}}
	if _, err := p.Tools(context.Background()); err == nil || !strings.Contains(err.Error(), "NOPE_NOT_SET") {
		t.Fatalf("%v", err)
	}
}

// ---- Streamable HTTP

type httpFake struct {
	*fakeServer
	srv      *httptest.Server
	sse      bool
	sessions map[string]bool
	mu2      sync.Mutex
	auth     string
	proto    string
	pongs    int
	nextSess int
}

func newHTTPFake(t *testing.T, sse bool) *httpFake {
	h := &httpFake{fakeServer: &fakeServer{}, sse: sse, sessions: map[string]bool{}}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu2.Lock()
		defer h.mu2.Unlock()
		if r.Method == http.MethodDelete {
			delete(h.sessions, r.Header.Get("Mcp-Session-Id"))
			w.WriteHeader(200)
			return
		}
		h.auth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		var m rpcMsg
		json.Unmarshal(b, &m)
		if m.isResponse() { // the client answering our ping
			h.pongs++
			w.WriteHeader(202)
			return
		}
		sid := r.Header.Get("Mcp-Session-Id")
		if m.Method != "initialize" {
			if sid == "" || !h.sessions[sid] {
				w.WriteHeader(404)
				return
			}
			h.proto = r.Header.Get("MCP-Protocol-Version")
		}
		resp := h.handle(m)
		if m.Method == "initialize" {
			h.nextSess++
			sid = fmt.Sprintf("s%d", h.nextSess)
			h.sessions[sid] = true
			w.Header().Set("Mcp-Session-Id", sid)
		}
		if resp == nil {
			w.WriteHeader(202)
			return
		}
		out, _ := json.Marshal(resp)
		if h.sse {
			w.Header().Set("Content-Type", "text/event-stream")
			fl := w.(http.Flusher)
			fmt.Fprint(w, ": comment\n\nevent: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{}}\n\n")
			fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"srv-1\",\"method\":\"ping\"}\n\n")
			fl.Flush()
			fmt.Fprintf(w, "data: %s\n\n", out)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(out)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func httpProvider(h *httpFake) *Provider {
	return &Provider{srv: Server{Name: "wiki", URL: h.srv.URL, Headers: map[string]string{"Authorization": "Bearer ${TOK}"}},
		getenv: func(k string) (string, bool) { return "t0k", k == "TOK" }, names: map[string]string{}}
}

func TestHTTPJSONAndSSEBothWork(t *testing.T) {
	for _, sse := range []bool{false, true} {
		t.Run(fmt.Sprint("sse=", sse), func(t *testing.T) {
			h := newHTTPFake(t, sse)
			p := httpProvider(h)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			tools, err := p.Tools(ctx)
			if err != nil || !strings.HasPrefix(names(tools), "wiki_echo") {
				t.Fatalf("%v %v", tools, err)
			}
			out, err := p.Call(ctx, "wiki_echo", json.RawMessage(`{"text":"x"}`), engine.CallContext{})
			if err != nil || out.Text != "x" {
				t.Fatalf("%+v %v", out, err)
			}
			h.mu2.Lock()
			auth, proto, pongs := h.auth, h.proto, h.pongs
			h.mu2.Unlock()
			if auth != "Bearer t0k" || proto != "2025-06-18" {
				t.Fatalf("headers: auth=%q proto=%q (the session id, the credentials and the negotiated version go on every request)", auth, proto)
			}
			if sse && pongs == 0 {
				t.Fatal("a ping the server sends inside the stream must be answered")
			}
			if h.saw("notifications/initialized") != 1 {
				t.Fatalf("hits %v", h.hits)
			}
			p.Close()
			h.mu2.Lock()
			defer h.mu2.Unlock()
			if len(h.sessions) != 0 {
				t.Fatalf("closing must end the session: %v", h.sessions)
			}
		})
	}
}

func TestHTTPSessionExpiryIsRecoveredTransparently(t *testing.T) {
	h := newHTTPFake(t, false)
	p := httpProvider(h)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := p.Tools(ctx); err != nil {
		t.Fatal(err)
	}
	h.mu2.Lock()
	h.sessions = map[string]bool{} // the server restarted and forgot us
	h.mu2.Unlock()
	out, err := p.Call(ctx, "wiki_echo", json.RawMessage(`{"text":"again"}`), engine.CallContext{})
	if err != nil || out.Text != "again" {
		t.Fatalf("%+v %v", out, err)
	}
	if h.saw("initialize") != 2 {
		t.Fatalf("a new session must have been opened: %v", h.hits)
	}
}

func TestHTTPRefusedCredentialsAreExplained(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) }))
	defer srv.Close()
	p := &Provider{srv: Server{Name: "w", URL: srv.URL}, getenv: os.LookupEnv, names: map[string]string{}}
	if _, err := p.Tools(context.Background()); err == nil || !strings.Contains(err.Error(), "credentials") {
		t.Fatalf("%v", err)
	}
}

func TestUnsupportedProtocolVersionIsRefused(t *testing.T) {
	h := newHTTPFake(t, false)
	h.fakeServer.proto = "1999-01-01"
	p := httpProvider(h)
	if _, err := p.Tools(context.Background()); err == nil || !strings.Contains(err.Error(), "1999-01-01") {
		t.Fatalf("%v", err)
	}
}

// ---- config

func TestParse(t *testing.T) {
	servers, err := Parse([]byte(`{"mcpServers": {
	  "b_files": {"command": "npx", "args": ["-y", "x"], "env": {"A": "${HOME}"}, "timeout_seconds": 30},
	  "a-wiki": {"type": "http", "url": "https://e/mcp", "headers": {"Authorization": "Bearer ${T}"}},
	  "off": {"command": "x", "disabled": true}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 3 || servers[0].Name != "a-wiki" || servers[1].Timeout != 30*time.Second || !servers[2].Disabled {
		t.Fatalf("%+v", servers)
	}
	if got := len(Providers(servers)); got != 2 {
		t.Fatalf("disabled servers get no provider, got %d", got)
	}
	for name, doc := range map[string]string{
		"both":        `{"servers":{"a":{"command":"x","url":"http://y"}}}`,
		"neither":     `{"servers":{"a":{}}}`,
		"sse":         `{"servers":{"a":{"type":"sse","url":"http://y"}}}`,
		"unknown":     `{"servers":{"a":{"command":"x","comand":"y"}}}`,
		"name":        `{"servers":{"1a":{"command":"x"}}}`,
		"both keys":   `{"servers":{},"mcpServers":{}}`,
		"bad json":    `{`,
		"type clash":  `{"servers":{"a":{"command":"x","type":"http"}}}`,
		"neg timeout": `{"servers":{"a":{"command":"x","timeout_seconds":-1}}}`,
	} {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if s, err := LoadFile("/nonexistent/mcp.json"); err != nil || s != nil {
		t.Errorf("a missing file means no servers: %v %v", s, err)
	}
}

func TestShippedExampleIsValid(t *testing.T) {
	servers, err := LoadFile("../../examples/mcp.json")
	if err != nil || len(servers) != 2 {
		t.Fatalf("%v %v", servers, err)
	}
	if len(Providers(servers)) != 0 {
		t.Fatal("the example ships disabled: copying it must not start anything")
	}
}
