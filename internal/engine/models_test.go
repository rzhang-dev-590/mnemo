package engine

import (
	"net/http/httptest"
	"strings"
	"testing"

	"mnemo/internal/testutil"
)

func TestConversationsPickTheirOwnBackendAndKeepIt(t *testing.T) {
	def := &testutil.Chat{Replies: []string{"来自默认", "来自默认2"}}
	g := &testutil.Chat{Replies: []string{"来自G", "来自G2"}}
	app, srv, st := newToolApp(t, def, nil, nil)
	app.initBackends([]Backend{{Name: "g", Label: "Gemini", Model: "g-1", Chat: g}})

	code, out := apiDo(t, srv, "GET", "/v1/backends?chat=a", "secret", "")
	list, _ := out["data"].([]any)
	if code != 200 || len(list) != 2 || strings.Contains(jsonNumber(out), "http") {
		t.Fatalf("%d %v", code, out)
	}
	if first := list[0].(map[string]any); first["name"] != "default" || first["current"] != true {
		t.Fatalf("%v", first)
	}

	// alice switches; bob does not
	if code, _ = apiDo(t, srv, "PUT", "/v1/backends?chat=alice", "secret", `{"name":"g"}`); code != 200 {
		t.Fatalf("switch -> %d", code)
	}
	if code, _ = apiDo(t, srv, "PUT", "/v1/backends?chat=alice", "secret", `{"name":"ghost"}`); code != 404 {
		t.Fatalf("unknown -> %d", code)
	}
	s := openStream(t, srv, "?chat=alice", nil)
	apiDo(t, srv, "POST", "/v1/messages?chat=alice", "secret", `{"text":"嗨"}`)
	if s.next(); s.next().Text != "来自G" {
		t.Fatal("alice's turn did not use her backend")
	}
	sb := openStream(t, srv, "?chat=bob", nil)
	apiDo(t, srv, "POST", "/v1/messages?chat=bob", "secret", `{"text":"嗨"}`)
	if sb.next(); sb.next().Text != "来自默认" {
		t.Fatal("bob must stay on the default")
	}
	if len(g.Calls) == 0 || len(def.Calls) == 0 {
		t.Fatalf("calls: g=%d default=%d", len(g.Calls), len(def.Calls))
	}

	// the choice is stored with the conversation, and a backend that disappears falls back to the default
	if _, out = apiDo(t, srv, "GET", "/v1/backends?chat=alice", "secret", ""); out["data"].([]any)[1].(map[string]any)["current"] != true {
		t.Fatalf("not remembered: %v", out)
	}
	app.initBackends(nil)
	if got := app.backendFor(app.chatFor(httptest.NewRequest("GET", "/", nil), "alice"), "").Name; got != "default" {
		t.Fatalf("fell back to %q", got)
	}
	_ = st
}

func TestModelCommandListsAndSwitches(t *testing.T) {
	app, srv, _ := newToolApp(t, &testutil.Chat{}, nil, nil)
	app.initBackends([]Backend{{Name: "g", Model: "g-1", Chat: &testutil.Chat{}}})
	_, out := apiDo(t, srv, "POST", "/v1/command", "secret", `{"text":"/model"}`)
	txt := out["text"].(string)
	if !strings.Contains(txt, "▶ default") || !strings.Contains(txt, "g — g-1") {
		t.Fatalf("%q", txt)
	}
	_, out = apiDo(t, srv, "POST", "/v1/command", "secret", `{"text":"/model g"}`)
	if !strings.Contains(out["text"].(string), "g-1") {
		t.Fatalf("%q", out["text"])
	}
	_, out = apiDo(t, srv, "POST", "/v1/command", "secret", `{"text":"/model"}`)
	if !strings.Contains(out["text"].(string), "▶ g") {
		t.Fatalf("%q", out["text"])
	}
	_, out = apiDo(t, srv, "POST", "/v1/command", "secret", `{"text":"/model nope"}`)
	if !strings.Contains(out["text"].(string), "没有叫") {
		t.Fatalf("%q", out["text"])
	}
}

func TestChatCompletionsModelFieldSelectsABackend(t *testing.T) {
	def := &testutil.Chat{Replies: []string{"来自默认"}}
	g := &testutil.Chat{Replies: []string{"来自G"}}
	app, srv, _ := newToolApp(t, def, nil, nil)
	app.initBackends([]Backend{{Name: "g", Model: "g-1", Chat: g}})
	_, models := apiDo(t, srv, "GET", "/v1/models", "secret", "")
	if !strings.Contains(jsonNumber(models), `"id":"g"`) {
		t.Fatalf("%v", models)
	}
	_, out := apiDo(t, srv, "POST", "/v1/chat/completions", "secret", `{"model":"g","user":"x","messages":[{"role":"user","content":"hi"}]}`)
	if c, _ := out["choices"].([]any); len(c) != 1 || !strings.Contains(jsonNumber(c[0]), "来自G") || len(def.Calls) != 0 {
		t.Fatalf("%v (default called %d times)", out, len(def.Calls))
	}
}
