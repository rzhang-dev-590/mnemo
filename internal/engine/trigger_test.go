package engine

import (
	"context"
	"fmt"
	"mnemo/internal/store"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func triggerPost(t *testing.T, srv *httptest.Server, key, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("POST", srv.URL+"/v1/trigger", strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestTriggerRunsScheduledTurnAndStoresOnlyReply(t *testing.T) {
	srv, app, chat := apiApp(t)
	tg := recOf(app)
	chat.Replies = []string{"早安！今天有三件事。"}
	if r := triggerPost(t, srv, "secret", `{"prompt":"查今天的新闻，给我晨报","label":"晨报"}`); r.StatusCode != 202 {
		t.Fatalf("status %d", r.StatusCode)
	}
	app.Wait()
	if got := tg.last(); got != "早安！今天有三件事。" {
		t.Fatalf("telegram got %q", got)
	}
	if len(chat.Calls) == 0 {
		t.Fatal("model not called")
	}
	var prompt string
	for _, m := range chat.Calls[0] {
		prompt += fmt.Sprint(m.Content) + "\n"
	}
	if !strings.Contains(prompt, "定时任务「晨报」") || !strings.Contains(prompt, "查今天的新闻，给我晨报") {
		t.Fatalf("instruction missing from prompt:\n%s", prompt)
	}
	var user, assistant int
	for _, m := range app.st.MessagesAfter(42, 0, 100) {
		switch m.Role {
		case "user":
			user++
		case "assistant":
			assistant++
		}
	}
	if user != 0 || assistant != 1 {
		t.Fatalf("stored user=%d assistant=%d, want 0/1", user, assistant)
	}
}

func TestTriggerValidation(t *testing.T) {
	srv, _, chat := apiApp(t)
	cases := []struct {
		key, body string
		want      int
	}{
		{"", `{"prompt":"x"}`, 401},
		{"bad", `{"prompt":"x"}`, 401},
		{"secret", `not json`, 400},
		{"secret", `{"prompt":"  "}`, 400},
		{"secret", `{"prompt":"` + strings.Repeat("字", triggerMaxPrompt+1) + `"}`, 400},
	}
	for _, c := range cases {
		if r := triggerPost(t, srv, c.key, c.body); r.StatusCode != c.want {
			t.Errorf("%q -> %d, want %d", c.body[:min(len(c.body), 30)], r.StatusCode, c.want)
		}
	}
	if len(chat.Calls) != 0 {
		t.Fatal("rejected requests must not reach the model")
	}
}

func TestEmptyScheduledReplyIsReported(t *testing.T) {
	srv, app, chat := apiApp(t)
	tg := recOf(app)
	chat.Replies = []string{"   "}
	triggerPost(t, srv, "secret", `{"prompt":"x","label":"空任务"}`)
	app.Wait()
	if !strings.Contains(tg.last(), "空任务") {
		t.Fatalf("user must hear about an empty result, got %q", tg.last())
	}
}

func TestResetClearsConversationButKeepsMemoryAndProfile(t *testing.T) {
	app, tg, chat, st := newApp(t, "42")
	chat.Replies = []string{"好的"}
	app.Handle(context.Background(), msg(42, "我是北京时间"))
	app.Wait() // the scripted maintenance pass runs in the background after the turn
	app.Handle(context.Background(), msg(42, "/profile set 在温哥华"))
	if _, err := st.AddMemory(store.Memory{Text: "用户周五交作业", Kind: "fact", Importance: 3, Status: "active"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSummary(42, "旧摘要：用户在 UTC+8", 1); err != nil {
		t.Fatal(err)
	}
	app.Handle(context.Background(), msg(42, "/reset"))
	if !strings.Contains(tg.last(), "/reset 确认") || st.Summary(42) == "" {
		t.Fatalf("a bare /reset must only explain: %q", tg.last())
	}
	app.Handle(context.Background(), msg(42, "/reset 确认"))
	if st.Summary(42) != "" || len(st.Unsummarized(42)) != 0 {
		t.Fatalf("summary=%q unsummarized=%d", st.Summary(42), len(st.Unsummarized(42)))
	}
	last := st.MessagesAfter(42, 0, 0)
	if st.ExtractedUpTo(42) != last[len(last)-1].ID || len(last) < 2 {
		t.Fatal("old turns must not be mined for memories, and must stay on disk")
	}
	found := false
	for _, m := range st.ActiveMemories() {
		found = found || m.Text == "用户周五交作业"
	}
	if !found || !strings.Contains(st.Core(), "温哥华") {
		t.Fatal("memories and the core profile must survive a reset")
	}
	chat.Calls = nil
	app.Handle(context.Background(), msg(42, "你好"))
	var prompt string
	for _, m := range chat.Calls[len(chat.Calls)-1] {
		prompt += fmt.Sprint(m.Content) + "\n"
	}
	if strings.Contains(prompt, "我是北京时间") || strings.Contains(prompt, "旧摘要") {
		t.Fatalf("old conversation leaked into the next prompt:\n%s", prompt)
	}
}
