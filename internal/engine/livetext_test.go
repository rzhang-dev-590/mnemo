package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mnemo/internal/config"
	"mnemo/internal/llm"
)

func feed(pieces ...string) string {
	var l liveText
	var out strings.Builder
	for _, p := range pieces {
		out.WriteString(l.push(p))
	}
	return out.String()
}

func TestLiveTextHidesThinkingAndLeadingMarkers(t *testing.T) {
	cases := []struct {
		name   string
		pieces []string
		want   string
	}{
		{"plain", []string{"你", "好", "呀"}, "你好呀"},
		{"think block", []string{"<thi", "nk>想一想", "</think>", "答案是 4"}, "答案是 4"},
		{"marker split", []string{"[", "[文", "字]]", "看这里"}, "看这里"},
		{"voice name marker", []string{"[[声:小雨]] ", "晚安"}, "晚安"},
		{"a bracket that is not a marker", []string{"[1]", " 是脚注"}, "[1] 是脚注"},
		{"markdown link at the start", []string{"[链接](http://x)"}, "[链接](http://x)"},
		{"angle bracket that is not a tag", []string{"3 <", " 5"}, "3 < 5"},
	}
	for _, c := range cases {
		if got := feed(c.pieces...); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// A backend that streams: round one writes a sentence and asks for a tool, round two writes the answer.
func streamingBackend(t *testing.T) (llm.Completer, *atomic.Int32) {
	var round atomic.Int32
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(s string) { w.Write([]byte("data: " + s + "\n\n")); w.(http.Flusher).Flush() }
		if round.Add(1) == 1 {
			send(`{"choices":[{"delta":{"content":"我先查一下。"}}]}`)
			send(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"s1","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"Example\"}"}}]}}]}`)
			send(`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":3}}`)
		} else {
			for _, p := range []string{"<think>嗯</think>", "[[文字]]", "查到", "了。"} {
				send(`{"choices":[{"delta":{"content":"` + p + `"}}]}`)
			}
			send(`{"choices":[],"usage":{"prompt_tokens":20,"completion_tokens":4}}`)
		}
		send("[DONE]")
	}))
	t.Cleanup(b.Close)
	return llm.New(config.Endpoint{BaseURL: b.URL, Model: "m", Timeout: 5 * time.Second}), &round
}

func TestAPITurnStreamsDeltasThenResetsOnToolCalls(t *testing.T) {
	search := searchServer(t)
	chat, _ := streamingBackend(t)
	app, srv, _ := newToolApp(t, chat, nil, func(c *config.Config) {
		c.SearchEnabled, c.SearchBase, c.SearchKey, c.MaxToolRounds = true, search.URL, "sk", 4
	})
	s := openStream(t, srv, "?chat=alice", nil)
	if code := postMessage(t, srv, `{"text":"查一下 Example","chat":"alice"}`); code != 202 {
		t.Fatalf("status %d", code)
	}
	var kinds []TurnEventKind
	var preview, final string
	for e := s.next(); e.Kind != EvText; e = s.next() {
		kinds = append(kinds, e.Kind)
		switch e.Kind {
		case EvDelta:
			preview += e.Text
		case EvReset:
			if preview != "我先查一下。" {
				t.Fatalf("reset after %q", preview)
			}
			preview = ""
		}
		final = preview
	}
	app.Wait()
	want := []TurnEventKind{EvUser, EvDelta, EvToolCall, EvToolResult, EvReset, EvDelta, EvDelta}
	if len(kinds) < len(want) {
		t.Fatalf("kinds: %v", kinds)
	}
	for i, k := range want {
		if kinds[i] != k {
			t.Fatalf("kinds[%d] = %s, want %s (all: %v)", i, kinds[i], k, kinds)
		}
	}
	if final != "查到了。" {
		t.Fatalf("the preview must end up as the visible reply, got %q", final)
	}
}

func TestTurnsWithoutStreamKeepTheOnePieceReply(t *testing.T) {
	app, _, _ := newToolApp(t, usageBackend(t), nil, nil) // a backend that streams or not, the turn did not ask for it
	var deltas int
	r, err := app.RespondTools(context.Background(), 42, "你好", nil, TurnOpts{OnEvent: func(e TurnEvent) {
		if e.Kind == EvDelta || e.Kind == EvReset {
			deltas++
		}
	}})
	if err != nil || deltas != 0 || r.Text != "好的。" {
		t.Fatalf("%q err=%v deltas=%d: Telegram and the completions API keep the one-piece reply", r.Text, err, deltas)
	}
}

func TestAPITurnWithoutToolsStreamsToo(t *testing.T) {
	var round atomic.Int32
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		round.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, p := range []string{"早", "安"} {
			w.Write([]byte(`data: {"choices":[{"delta":{"content":"` + p + `"}}]}` + "\n\n"))
			w.(http.Flusher).Flush()
		}
		w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer b.Close()
	chat := llm.New(config.Endpoint{BaseURL: b.URL, Model: "m", Timeout: 5 * time.Second})
	app, _, _ := newToolApp(t, chat, nil, nil) // no search, no plugins: the model is offered no tools
	var kinds []TurnEventKind
	r, err := app.RespondTools(context.Background(), 42, "你好", nil, TurnOpts{Stream: true, OnEvent: func(e TurnEvent) { kinds = append(kinds, e.Kind) }})
	if err != nil || r.Text != "早安" {
		t.Fatalf("%q %v", r.Text, err)
	}
	if len(kinds) < 4 || kinds[1] != EvDelta || kinds[2] != EvDelta || kinds[len(kinds)-1] != EvText {
		t.Fatalf("a turn without tools must still stream: %v", kinds)
	}
}
