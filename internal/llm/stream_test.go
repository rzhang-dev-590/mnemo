package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mnemo/internal/config"
)

func sse(w http.ResponseWriter, chunks ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, c := range chunks {
		w.Write([]byte("data: " + c + "\n\n"))
		w.(http.Flusher).Flush()
	}
}

func newStreamClient(h http.HandlerFunc) (*Client, func()) {
	srv := httptest.NewServer(h)
	return New(config.Endpoint{BaseURL: srv.URL, Model: "m", Timeout: 2 * time.Second}), srv.Close
}

func TestCompleteStreamDeliversPiecesAndTheFullResult(t *testing.T) {
	c, stop := newStreamClient(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		if req["stream"] != true {
			t.Error("stream not requested")
		}
		sse(w,
			`{"choices":[{"delta":{"role":"assistant","reasoning_content":"想"}}]}`,
			`{"choices":[{"delta":{"content":"你"}}]}`,
			`{"choices":[{"delta":{"content":"好"}}]}`,
			`{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":2,"prompt_cache_hit_tokens":60,"prompt_cache_miss_tokens":40}}`,
			`[DONE]`)
	})
	defer stop()
	ctx, sink := WithUsageSink(context.Background())
	var pieces []string
	r, err := c.CompleteStream(ctx, []Message{Text("user", "x")}, nil, 0, func(s string) { pieces = append(pieces, s) })
	if err != nil || r.Text != "你好" || r.Reasoning != "想" || strings.Join(pieces, "|") != "你|好" {
		t.Fatalf("%+v %v %v", r, err, pieces)
	}
	if u, n := sink.Total(); n != 1 || u != (Usage{Hit: 60, Miss: 40, Out: 2}) {
		t.Fatalf("usage %+v n=%d", u, n)
	}
}

func TestCompleteStreamAssemblesToolCalls(t *testing.T) {
	c, stop := newStreamClient(func(w http.ResponseWriter, r *http.Request) {
		sse(w,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"web_search","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"query\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"x\"}"}},{"index":1,"id":"b","function":{"name":"fetch","arguments":"{}"}}]}}]}`,
			`[DONE]`)
	})
	defer stop()
	r, err := c.CompleteStream(context.Background(), nil, json.RawMessage(`[{}]`), 0, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	var calls []struct {
		ID, Type string
		Function struct{ Name, Arguments string }
	}
	if err := json.Unmarshal(r.ToolCalls, &calls); err != nil || len(calls) != 2 ||
		calls[0].ID != "a" || calls[0].Function.Name != "web_search" || calls[0].Function.Arguments != `{"query":"x"}` ||
		calls[1].ID != "b" || calls[1].Type != "function" {
		t.Fatalf("%s %v", r.ToolCalls, err)
	}
}

func TestCompleteStreamFallsBackWhenTheBackendCannotStream(t *testing.T) {
	var streamed, plain int
	c, stop := newStreamClient(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		if req["stream"] == true {
			streamed++
			w.WriteHeader(400)
			w.Write([]byte(`{"error":"stream unsupported"}`))
			return
		}
		plain++
		w.Write([]byte(`{"choices":[{"message":{"content":"整段回复"}}],"usage":{"prompt_tokens":10,"completion_tokens":4}}`))
	})
	defer stop()
	ctx, sink := WithUsageSink(context.Background())
	var pieces []string
	r, err := c.CompleteStream(ctx, nil, nil, 0, func(s string) { pieces = append(pieces, s) })
	if err != nil || r.Text != "整段回复" || len(pieces) != 1 || pieces[0] != "整段回复" || streamed != 1 || plain != 1 {
		t.Fatalf("%+v %v %v s=%d p=%d", r, err, pieces, streamed, plain)
	}
	if u, n := sink.Total(); n != 1 || u.Out != 4 {
		t.Fatalf("usage counted once: %+v n=%d", u, n)
	}
}

func TestCompleteStreamFallsBackOnNonSSEAnswer(t *testing.T) {
	c, stop := newStreamClient(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"普通回复"}}]}`)) // ignores "stream": true
	})
	defer stop()
	r, err := c.CompleteStream(context.Background(), nil, nil, 0, func(string) {})
	if err != nil || r.Text != "普通回复" {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestStreamedToolCallsKeepUnknownFieldsAndTolerateMissingIndex(t *testing.T) {
	c, stop := newStreamClient(func(w http.ResponseWriter, r *http.Request) {
		sse(w,
			// no "index" at all, whole call in one fragment, with a vendor field that must survive (thought signature)
			`{"choices":[{"delta":{"tool_calls":[{"id":"g1","type":"function","extra_content":{"google":{"thought_signature":"SIG=="}},"function":{"name":"task_list","arguments":"{}"}}]}}]}`,
			// a second call arrives in pieces, still without index: the id starts it, the next fragment continues it
			`{"choices":[{"delta":{"tool_calls":[{"id":"g2","function":{"name":"web_search","arguments":"{\"query\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"\"x\"}"}}]}}]}`,
			`[DONE]`)
	})
	defer stop()
	r, err := c.CompleteStream(context.Background(), nil, json.RawMessage(`[{}]`), 0, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	var calls []map[string]any
	if err := json.Unmarshal(r.ToolCalls, &calls); err != nil || len(calls) != 2 {
		t.Fatalf("%s %v", r.ToolCalls, err)
	}
	sig := calls[0]["extra_content"].(map[string]any)["google"].(map[string]any)["thought_signature"]
	if sig != "SIG==" || calls[0]["id"] != "g1" || calls[0]["function"].(map[string]any)["name"] != "task_list" {
		t.Fatalf("call 0: %v", calls[0])
	}
	f1 := calls[1]["function"].(map[string]any)
	if calls[1]["id"] != "g2" || f1["name"] != "web_search" || f1["arguments"] != `{"query":"x"}` {
		t.Fatalf("call 1: %v", calls[1])
	}
}
