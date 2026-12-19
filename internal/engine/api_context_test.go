package engine

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"mnemo/internal/testutil"
)

func getCtx(t *testing.T, base, key, chat string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("GET", base+"/v1/context?chat="+chat, nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var v map[string]any
	json.Unmarshal(b, &v)
	return resp.StatusCode, v
}

func TestContextShowsWhatTheNextTurnSends(t *testing.T) {
	chat := &testutil.Chat{}
	app, srv, st := newToolApp(t, chat, nil, nil)
	if code, _ := getCtx(t, srv.URL, "", "42"); code != 401 {
		t.Fatalf("the context holds the persona and memories: it needs the key, got %d", code)
	}
	app.Handle(context.Background(), msg(42, "你好呀"))
	before := len(st.Unsummarized(42))
	code, v := getCtx(t, srv.URL, "secret", "42")
	if code != 200 {
		t.Fatalf("%d %v", code, v)
	}
	if len(st.Unsummarized(42)) != before {
		t.Fatal("looking at the context must not change the conversation")
	}
	msgs := v["messages"].([]any)
	sys := msgs[0].(map[string]any)
	secs := sys["sections"].([]any)
	if sys["role"] != "system" || len(secs) == 0 || secs[0].(map[string]any)["title"] != "人设" || secs[0].(map[string]any)["tokens"].(float64) <= 0 {
		t.Fatalf("system message: %v", sys)
	}
	var hist []string
	for _, m := range msgs[1:] {
		hist = append(hist, m.(map[string]any)["content"].(string))
	}
	if !strings.Contains(strings.Join(hist, "|"), "你好呀") || !strings.Contains(hist[len(hist)-1], "当前时间") {
		t.Fatalf("history and the final block: %q", hist)
	}
	if v["tokens"].(float64) <= 0 || v["tools"] == nil {
		t.Fatalf("%v", v)
	}
	// the system prompt of a real turn is the one the page showed
	app.Handle(context.Background(), msg(42, "再来一句"))
	last := chat.Calls[len(chat.Calls)-1]
	var sent string
	if c, ok := last[0].Content.(string); ok {
		sent = c
	}
	if !strings.HasPrefix(sent, strings.TrimSpace(secs[0].(map[string]any)["content"].(string))) {
		t.Fatalf("the persona the page showed is not what the turn sent:\n%s", sent)
	}
}
