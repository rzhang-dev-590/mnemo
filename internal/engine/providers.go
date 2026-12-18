package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
)

// A ToolProvider supplies tools to the model from outside the engine: the MCP client (internal/mcp) is one, and a fork
// can write its own. The engine knows nothing about how a provider reaches its tools. It lists them, offers them to the
// model, and runs the calls the model makes, with the same limits and delivery rules as for HTTP plugin tools.
// Providers are handed over in Deps.Providers; with none the engine behaves exactly as before.
//
// A provider keeps no conversation state: a call is told which conversation it belongs to, and that is all.
type ToolProvider interface {
	// Name identifies the provider in /plugins and in logs.
	Name() string
	// Tools lists what the provider offers now. Names must be unique across everything the model sees; the engine
	// skips a tool whose name is invalid, reserved or already taken. It is called at startup, on /plugins reload, and
	// again (at most once a minute) while the provider has offered nothing.
	Tools(ctx context.Context) ([]ProviderTool, error)
	// Call runs one tool. arguments is a JSON object. An error is shown to the model as a failed call.
	Call(ctx context.Context, tool string, arguments json.RawMessage, c CallContext) (ToolOutput, error)
}

// ProviderTool is one tool a provider offers; Parameters is a JSON Schema object (empty: no parameters).
type ProviderTool struct {
	Name        string
	Description string
	Parameters  json.RawMessage
}

// CallContext says where a call comes from.
type CallContext struct {
	Chat     int64
	Channel  string // "api"
	Timezone string
}

// ToolOutput is what a call produced. Notify is shown to the user at once, whatever the model says afterwards.
type ToolOutput struct {
	Text   string
	Notify string
	Files  []OutFile
}

type provEntry struct {
	p       ToolProvider
	tools   map[string]json.RawMessage // exposed name -> OpenAI-format definition
	names   []string
	lastTry time.Time
	err     string
}

type providerSet struct {
	mu   sync.Mutex
	disc sync.Mutex // serialises discovery
	list []*provEntry
}

func newProviderSet(ps []ToolProvider) *providerSet {
	s := &providerSet{}
	for _, p := range ps {
		if p != nil {
			s.list = append(s.list, &provEntry{p: p, tools: map[string]json.RawMessage{}})
		}
	}
	return s
}

func (s *providerSet) empty() bool { return len(s.list) == 0 }

func (s *providerSet) owner(name string) *provEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.list {
		if _, ok := e.tools[name]; ok {
			return e
		}
	}
	return nil
}

func (s *providerSet) has(name string) bool { return s.owner(name) != nil }

func (s *providerSet) defs() []json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	byName := map[string]json.RawMessage{}
	for _, e := range s.list {
		for n, d := range e.tools {
			names = append(names, n)
			byName[n] = d
		}
	}
	sort.Strings(names) // a stable order keeps the prompt prefix (and the provider's cache) stable
	out := make([]json.RawMessage, 0, len(names))
	for _, n := range names {
		out = append(out, byName[n])
	}
	return out
}

// refreshProvider reloads one provider's tool list. On failure the tools it offered before stay in place.
func (a *App) refreshProvider(ctx context.Context, e *provEntry) {
	ctx, cancel := context.WithTimeout(ctx, pluginDiscoverTO)
	defer cancel()
	list, err := e.p.Tools(ctx)
	s := a.provs
	s.mu.Lock()
	defer s.mu.Unlock()
	e.lastTry = a.now()
	if err != nil {
		e.err = err.Error()
		slog.Warn("tool provider failed", "provider", e.p.Name(), "err", err)
		return
	}
	e.err = ""
	fresh := map[string]json.RawMessage{}
	for _, t := range list {
		taken := func() string {
			if a.plug.has(t.Name) {
				return "an HTTP plugin tool"
			}
			for _, o := range s.list {
				if o != e {
					if _, ok := o.tools[t.Name]; ok {
						return "provider " + o.p.Name()
					}
				}
			}
			return ""
		}()
		switch {
		case !pluginNameRE.MatchString(t.Name):
			slog.Warn("provider tool skipped: invalid name", "provider", e.p.Name(), "name", t.Name)
			continue
		case builtinNames[t.Name]:
			slog.Warn("provider tool skipped: name reserved by a built-in tool", "provider", e.p.Name(), "name", t.Name)
			continue
		case taken != "":
			slog.Warn("provider tool skipped: name already provided", "provider", e.p.Name(), "name", t.Name, "by", taken)
			continue
		}
		params := t.Parameters
		var probe map[string]any
		if len(params) == 0 || json.Unmarshal(params, &probe) != nil || probe == nil {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		def, _ := json.Marshal(map[string]any{"type": "function", "function": map[string]any{
			"name": t.Name, "description": truncate(t.Description, 2000), "parameters": params,
		}})
		fresh[t.Name] = def
	}
	e.tools = fresh
	e.names = e.names[:0]
	for n := range fresh {
		e.names = append(e.names, n)
	}
	sort.Strings(e.names)
}

// discoverProviders reloads every provider.
func (a *App) discoverProviders(ctx context.Context) {
	if a.provs.empty() {
		return
	}
	a.provs.disc.Lock()
	defer a.provs.disc.Unlock()
	for _, e := range a.provs.list {
		a.refreshProvider(ctx, e)
	}
}

// ensureProviders retries providers that have offered nothing yet, at most once a minute each.
func (a *App) ensureProviders(ctx context.Context) {
	if a.provs.empty() {
		return
	}
	a.provs.mu.Lock()
	var todo []*provEntry
	for _, e := range a.provs.list {
		if len(e.tools) == 0 && a.now().Sub(e.lastTry) >= pluginRetryInterval {
			todo = append(todo, e)
		}
	}
	a.provs.mu.Unlock()
	if len(todo) == 0 {
		return
	}
	a.provs.disc.Lock()
	defer a.provs.disc.Unlock()
	for _, e := range todo {
		a.refreshProvider(ctx, e)
	}
}

func (a *App) providerStatus() string {
	s := a.provs
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	for _, e := range s.list {
		switch {
		case e.err != "":
			fmt.Fprintf(&b, "✗ %s\n   %s\n", e.p.Name(), truncate(e.err, 160))
		case e.lastTry.IsZero():
			fmt.Fprintf(&b, "… %s（尚未连接）\n", e.p.Name())
		default:
			fmt.Fprintf(&b, "✓ %s\n   %s\n", e.p.Name(), strings.Join(e.names, ", "))
		}
	}
	return strings.TrimSpace(b.String())
}

// callProvider runs a provider tool and turns its output into the text the model sees, delivering files and notices
// the same way an HTTP plugin's are.
func (a *App) callProvider(ctx context.Context, c toolCall, ts *turnState) string {
	e := a.provs.owner(c.Function.Name)
	if e == nil {
		return "工具不存在"
	}
	args := json.RawMessage(strings.TrimSpace(c.Function.Arguments))
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	var probe map[string]any
	if json.Unmarshal(args, &probe) != nil || probe == nil {
		return "参数不是合法的 JSON 对象"
	}
	cctx, cancel := context.WithTimeout(ctx, a.cfg.PluginTimeout)
	defer cancel()
	out, err := e.p.Call(cctx, c.Function.Name, args, CallContext{Chat: ts.chat, Channel: "api", Timezone: a.cfg.Loc.String()})
	if err != nil {
		return "工具调用失败：" + truncate(err.Error(), 300)
	}
	if n := strings.TrimSpace(out.Notify); n != "" && ts.notify != nil {
		ts.notify(truncate(n, pluginMaxNotify))
	}
	return finishToolOutput(ts, out.Text, out.Files)
}

// finishToolOutput applies the delivery limits to a tool's files and builds the text for the model.
func finishToolOutput(ts *turnState, text string, files []OutFile) string {
	var notes []string
	for i, f := range files {
		name := safeFileName(f.Name)
		switch {
		case i >= pluginMaxFiles:
			notes = append(notes, "[文件过多，已忽略："+name+"]")
		case len(f.Data) == 0:
			notes = append(notes, "[空文件，已忽略："+name+"]")
		case len(f.Data) > pluginMaxFile:
			notes = append(notes, "[文件超过大小上限，已忽略："+name+"]")
		case !ts.deliver:
			notes = append(notes, "[已生成 "+name+"，但当前渠道无法发送文件，请告诉用户]")
		default:
			mime := f.Mime
			if mime == "" {
				mime = "application/octet-stream"
			}
			ts.files = append(ts.files, OutFile{Name: name, Mime: mime, Data: f.Data})
			notes = append(notes, "[文件已发送给用户："+name+"]")
		}
	}
	res := truncate(strings.TrimSpace(text), pluginMaxText)
	if len(notes) > 0 {
		res = strings.TrimSpace(res + "\n" + strings.Join(notes, "\n"))
	}
	if res == "" {
		res = "完成（无输出）"
	}
	return res
}
