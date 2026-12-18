package engine

import (
	"context"
	"encoding/json"
	"errors"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mnemo/internal/config"
	"mnemo/internal/llm"
	"mnemo/internal/store"
	"mnemo/internal/testutil"
)

type fakeProvider struct {
	name  string
	mu    sync.Mutex
	tools []ProviderTool
	err   error
	calls []string
	got   CallContext
	out   ToolOutput
	cerr  error
}

func (f *fakeProvider) Name() string { return f.name }
func (f *fakeProvider) Tools(context.Context) ([]ProviderTool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tools, f.err
}
func (f *fakeProvider) Call(_ context.Context, tool string, args json.RawMessage, c CallContext) (ToolOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, tool+" "+string(args))
	f.got = c
	return f.out, f.cerr
}

func providerApp(t *testing.T, chat llm.Completer, ps ...ToolProvider) *App {
	t.Helper()
	dir := t.TempDir()
	cfg, _ := config.Load(func(k string) string {
		return map[string]string{"DATA_DIR": dir, "ALLOWED_USER_IDS": "42", "EXTRACT_EVERY": "100", "LLM_MODEL": "m", "API_KEY": "secret"}[k]
	})
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	app, err := newBound(cfg, Deps{Store: st, Chat: chat, Maint: &testutil.Chat{}, Embed: &testutil.Embed{Name: "e"}, Providers: ps, Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	app.discoverProviders(context.Background())
	return app
}

func TestProviderToolsAreOfferedCalledAndTheirFilesDelivered(t *testing.T) {
	p := &fakeProvider{name: "docs", tools: []ProviderTool{{Name: "make_note", Description: "d", Parameters: json.RawMessage(`{"type":"object","properties":{"t":{"type":"string"}}}`)}},
		out: ToolOutput{Text: "写好了", Notify: "已保存", Files: []OutFile{{Name: "n.txt", Mime: "text/plain", Data: []byte("hello")}}}}
	chat := &testutil.ToolChat{Script: []llm.Result{callTool("make_note", `{"t":"x"}`), {Text: "好了"}}}
	app := providerApp(t, chat, p)
	app.Handle(context.Background(), msg(42, "记一下"))
	tg := recOf(app)
	if names := toolNames(t, chat.ToolsSeen[0]); strings.Join(names, ",") != "make_note" {
		t.Fatalf("offered %v", names)
	}
	if len(p.calls) != 1 || p.calls[0] != `make_note {"t":"x"}` || p.got.Chat != 42 || p.got.Channel != "api" || p.got.Timezone == "" {
		t.Fatalf("call %v ctx %+v", p.calls, p.got)
	}
	if len(tg.files) != 1 || string(tg.files[0].Data) != "hello" {
		t.Fatalf("files %+v", tg.files)
	}
	if got := joinContents(chat.Calls[1]); !strings.Contains(got, "写好了") || !strings.Contains(got, "文件已发送给用户：n.txt") {
		t.Fatalf("the model must see the result and the receipt: %s", got)
	}
	if !strings.Contains(strings.Join(tg.sent, "|"), "已保存") {
		t.Fatalf("notify must reach the user: %v", tg.sent)
	}
}

func TestProviderToolNamesAreChecked(t *testing.T) {
	a := &fakeProvider{name: "a", tools: []ProviderTool{{Name: "ok"}, {Name: "1bad"}, {Name: "web_search"}, {Name: "dup"}}}
	b := &fakeProvider{name: "b", tools: []ProviderTool{{Name: "dup"}, {Name: "other"}}}
	app := providerApp(t, &testutil.Chat{}, a, b)
	var got []string
	for _, d := range app.provs.defs() {
		var v struct{ Function struct{ Name string } }
		json.Unmarshal(d, &v)
		got = append(got, v.Function.Name)
	}
	if strings.Join(got, ",") != "dup,ok,other" {
		t.Fatalf("offered %v: invalid and reserved names are skipped, the first provider keeps a shared name", got)
	}
	if o := app.provs.owner("dup"); o == nil || o.p.Name() != "a" {
		t.Fatalf("owner of dup: %+v", o)
	}
}

func TestProviderFailureIsReportedAndRecovers(t *testing.T) {
	p := &fakeProvider{name: "flaky", err: errors.New("连不上")}
	app := providerApp(t, &testutil.Chat{}, p)
	if s := app.pluginStatus(); !strings.Contains(s, "✗ flaky") || !strings.Contains(s, "连不上") {
		t.Fatalf("status %q", s)
	}
	p.mu.Lock()
	p.err, p.tools = nil, []ProviderTool{{Name: "back"}}
	p.mu.Unlock()
	app.Handle(context.Background(), msg(42, "/plugins reload"))
	if s := recOf(app).last(); !strings.Contains(s, "✓ flaky") || !strings.Contains(s, "back") {
		t.Fatalf("after reload: %q", s)
	}
}

func TestProviderCallErrorGoesToTheModelNotTheUser(t *testing.T) {
	p := &fakeProvider{name: "p", tools: []ProviderTool{{Name: "boom"}}, cerr: errors.New("磁盘满了")}
	chat := &testutil.ToolChat{Script: []llm.Result{callTool("boom", `{}`), {Text: "没成功"}}}
	app := providerApp(t, chat, p)
	app.Handle(context.Background(), msg(42, "试试"))
	if got := joinContents(chat.Calls[1]); !strings.Contains(got, "工具调用失败：磁盘满了") {
		t.Fatalf("%s", got)
	}
	if recOf(app).last() != "没成功" {
		t.Fatalf("%v", recOf(app).sent)
	}
}

func TestNoProvidersIsTheOrdinaryEngine(t *testing.T) {
	app := providerApp(t, &testutil.Chat{})
	if !app.provs.empty() || len(app.provs.defs()) != 0 || app.providerStatus() != "" {
		t.Fatal("an engine without providers must not know they exist")
	}
}

// Optional parts stay optional: nothing in the engine (or in any other package but the entry point) may import
// internal/mcp, so a fork can delete that package and one line of cmd/mnemo/main.go and still build.
func TestOnlyTheEntryPointImportsMCP(t *testing.T) {
	root := filepath.Join("..", "..")
	var bad []string
	filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		if strings.HasPrefix(rel, filepath.Join("internal", "mcp")) || strings.HasPrefix(rel, filepath.Join("cmd", "mnemo")+string(filepath.Separator)) {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return nil
		}
		for _, imp := range f.Imports {
			if strings.Contains(imp.Path.Value, "internal/mcp") {
				bad = append(bad, rel)
			}
		}
		return nil
	})
	if len(bad) > 0 {
		t.Fatalf("these import internal/mcp: %v", bad)
	}
}
