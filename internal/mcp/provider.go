package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"

	"mnemo/internal/engine"
)

var _ engine.ToolProvider = (*Provider)(nil)

const (
	maxPages = 20
	maxTools = 500
)

// Provider is one MCP server as an engine.ToolProvider. It connects when first needed and reconnects after the
// server died or dropped the session.
type Provider struct {
	srv    Server
	getenv func(string) (string, bool)
	hc     *http.Client // nil: a default client

	mu    sync.Mutex
	t     transport
	names map[string]string // tool name shown to the model -> the server's name for it
}

// Providers makes one provider per enabled server. Nothing is started until the engine asks for the tools.
func Providers(servers []Server) []engine.ToolProvider {
	var out []engine.ToolProvider
	for _, s := range servers {
		if s.Disabled {
			continue
		}
		out = append(out, &Provider{srv: s, getenv: os.LookupEnv, names: map[string]string{}})
	}
	return out
}

func (p *Provider) Name() string { return "mcp:" + p.srv.Name }

// Close stops the server (stdio) or ends the session (HTTP). The entry point calls it at shutdown.
func (p *Provider) Close() error {
	p.mu.Lock()
	t := p.t
	p.t = nil
	p.mu.Unlock()
	if t != nil {
		t.close()
	}
	return nil
}

// connect returns a live, initialized transport, starting one when there is none.
func (p *Provider) connect(ctx context.Context) (transport, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.t != nil && p.t.alive() {
		return p.t, nil
	}
	if p.t != nil {
		p.t.close()
		p.t = nil
	}
	var t transport
	var err error
	if p.srv.Command != "" {
		t, err = startStdio(p.srv, p.getenv)
	} else {
		t, err = newHTTP(p.srv, p.getenv, p.hc)
	}
	if err != nil {
		return nil, err
	}
	if err := initialize(ctx, t); err != nil {
		t.close()
		return nil, err
	}
	p.t = t
	return t, nil
}

func initialize(ctx context.Context, t transport) error {
	raw, err := t.call(ctx, "initialize", map[string]any{
		"protocolVersion": protocolVersions[0],
		"capabilities":    map[string]any{}, // no sampling, roots or elicitation
		"clientInfo":      map[string]any{"name": "mnemo", "version": "1"},
	})
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	var res struct {
		ProtocolVersion string `json:"protocolVersion"`
		Capabilities    struct {
			Tools *json.RawMessage `json:"tools"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("initialize: unreadable answer: %w", err)
	}
	ok := false
	for _, v := range protocolVersions {
		ok = ok || v == res.ProtocolVersion
	}
	if !ok {
		return fmt.Errorf("the server speaks protocol %q, this client supports %s", res.ProtocolVersion, strings.Join(protocolVersions, ", "))
	}
	if h, isHTTP := t.(*httpT); isHTTP {
		h.setProtocol(res.ProtocolVersion)
	}
	if err := t.notify(ctx, "notifications/initialized", nil); err != nil {
		return fmt.Errorf("initialized: %w", err)
	}
	return nil
}

var badNameChars = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// exposedName is the tool's name as the model sees it: the server's name in front (so two servers can both have a
// "search"), and only characters every model API accepts.
func exposedName(server, tool string) string {
	n := server + "_" + badNameChars.ReplaceAllString(tool, "_")
	if len(n) > 64 {
		n = n[:64]
	}
	return n
}

type mcpTool struct {
	Name        string          `json:"name"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// Tools lists the server's tools, following the paging cursor.
func (p *Provider) Tools(ctx context.Context) ([]engine.ProviderTool, error) {
	t, err := p.connect(ctx)
	if err != nil {
		return nil, err
	}
	var all []mcpTool
	cursor := ""
	for page := 0; ; page++ {
		if page >= maxPages {
			slog.Warn("mcp: too many pages of tools, the rest is ignored", "server", p.srv.Name)
			break
		}
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		raw, err := t.call(ctx, "tools/list", params)
		if err != nil {
			return nil, fmt.Errorf("tools/list: %w", err)
		}
		var res struct {
			Tools      []mcpTool `json:"tools"`
			NextCursor string    `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, fmt.Errorf("tools/list: unreadable answer: %w", err)
		}
		all = append(all, res.Tools...)
		if res.NextCursor == "" || len(all) >= maxTools {
			break
		}
		cursor = res.NextCursor
	}
	names := map[string]string{}
	var out []engine.ProviderTool
	for _, mt := range all {
		if mt.Name == "" {
			continue
		}
		n := exposedName(p.srv.Name, mt.Name)
		if prev, dup := names[n]; dup {
			slog.Warn("mcp: two tools get the same name, the second is skipped", "server", p.srv.Name, "name", n, "first", prev, "second", mt.Name)
			continue
		}
		names[n] = mt.Name
		desc := mt.Description
		if desc == "" {
			desc = mt.Title
		}
		out = append(out, engine.ProviderTool{Name: n, Description: desc, Parameters: mt.InputSchema})
	}
	p.mu.Lock()
	p.names = names
	p.mu.Unlock()
	return out, nil
}

// Call runs one tool. A tool that reports its own failure (isError) is a result the model can read, not a transport
// error.
func (p *Provider) Call(ctx context.Context, tool string, args json.RawMessage, _ engine.CallContext) (engine.ToolOutput, error) {
	p.mu.Lock()
	orig, ok := p.names[tool]
	p.mu.Unlock()
	if !ok {
		return engine.ToolOutput{}, fmt.Errorf("%s has no tool %q (try /plugins reload)", p.Name(), tool)
	}
	if p.srv.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.srv.Timeout)
		defer cancel()
	}
	var raw json.RawMessage
	for attempt := 0; ; attempt++ {
		t, err := p.connect(ctx)
		if err != nil {
			return engine.ToolOutput{}, err
		}
		raw, err = t.call(ctx, "tools/call", map[string]any{"name": orig, "arguments": args})
		if errors.Is(err, errSessionExpired) && attempt == 0 { // nothing ran on the server: safe to start a new session and try again
			continue
		}
		if err != nil {
			var re *rpcError
			if errors.As(err, &re) {
				return engine.ToolOutput{}, err
			}
			if !t.alive() {
				p.mu.Lock()
				if p.t == t {
					p.t = nil
				}
				p.mu.Unlock()
				t.close()
			}
			if ctx.Err() != nil {
				return engine.ToolOutput{}, fmt.Errorf("%s: %w", p.Name(), ctx.Err())
			}
			return engine.ToolOutput{}, err
		}
		break
	}
	return convertResult(raw)
}

type content struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
	URI      string `json:"uri"`
	Name     string `json:"name"`
	Resource *struct {
		URI      string `json:"uri"`
		Text     string `json:"text"`
		Blob     string `json:"blob"`
		MimeType string `json:"mimeType"`
	} `json:"resource"`
}

func convertResult(raw json.RawMessage) (engine.ToolOutput, error) {
	var res struct {
		Content           []content       `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return engine.ToolOutput{}, fmt.Errorf("unreadable tool result: %w", err)
	}
	var out engine.ToolOutput
	var texts []string
	nfile := 0
	addFile := func(prefix, mt, b64 string) {
		data, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(data) == 0 {
			texts = append(texts, "[无法读取的"+prefix+"数据]")
			return
		}
		nfile++
		out.Files = append(out.Files, engine.OutFile{Name: fmt.Sprintf("%s-%d%s", prefix, nfile, extFor(mt)), Mime: mt, Data: data})
	}
	for _, c := range res.Content {
		switch c.Type {
		case "text":
			texts = append(texts, c.Text)
		case "image":
			addFile("image", c.MimeType, c.Data)
		case "audio":
			addFile("audio", c.MimeType, c.Data)
		case "resource":
			if c.Resource == nil {
				continue
			}
			if c.Resource.Text != "" {
				texts = append(texts, c.Resource.Text)
			} else if c.Resource.Blob != "" {
				addFile("resource", c.Resource.MimeType, c.Resource.Blob)
			}
		case "resource_link":
			texts = append(texts, strings.TrimSpace("[资源] "+c.Name+" "+c.URI))
		}
	}
	if len(texts) == 0 && len(res.StructuredContent) > 0 && string(res.StructuredContent) != "null" {
		texts = append(texts, string(res.StructuredContent))
	}
	out.Text = strings.Join(texts, "\n")
	if res.IsError {
		if strings.TrimSpace(out.Text) == "" {
			out.Text = "（没有说明）"
		}
		out.Text = "[工具报错] " + out.Text
	}
	return out, nil
}

func extFor(mt string) string {
	if mt == "" {
		return ""
	}
	base, _, _ := mime.ParseMediaType(mt)
	switch base {
	case "image/jpeg":
		return ".jpg"
	case "audio/mpeg":
		return ".mp3"
	case "audio/wav", "audio/x-wav":
		return ".wav"
	}
	if exts, _ := mime.ExtensionsByType(base); len(exts) > 0 {
		return exts[0]
	}
	return ""
}
