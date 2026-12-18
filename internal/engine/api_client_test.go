package engine

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mnemo/internal/testutil"
)

func apiDo(t *testing.T, srv *httptest.Server, method, path, key, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var out map[string]any
	json.Unmarshal(b, &out)
	return resp.StatusCode, out
}

func TestHistoryPagesBackAndKeepsConversationsApart(t *testing.T) {
	app, srv, _ := newToolApp(t, &testutil.Chat{Replies: []string{"回复"}}, nil, nil)
	for _, text := range []string{"一", "二", "三"} {
		if code, _ := apiDo(t, srv, "POST", "/v1/messages", "secret", `{"text":"`+text+`","chat":"alice"}`); code != 202 {
			t.Fatal(code)
		}
		app.Wait()
	}
	apiDo(t, srv, "POST", "/v1/messages", "secret", `{"text":"别人","chat":"bob"}`)
	app.Wait()

	code, page := apiDo(t, srv, "GET", "/v1/history?chat=alice&limit=4", "secret", "")
	data := page["data"].([]any)
	if code != 200 || len(data) != 4 || page["has_more"] != true {
		t.Fatalf("%d %v", code, page)
	}
	first := data[0].(map[string]any)
	if first["content"] != "二" || data[3].(map[string]any)["content"] != "回复" {
		t.Fatalf("newest page, oldest first: %v", data)
	}
	_, older := apiDo(t, srv, "GET", "/v1/history?chat=alice&before="+strconvID(first["id"])+"&limit=10", "secret", "")
	d2 := older["data"].([]any)
	if len(d2) != 2 || d2[0].(map[string]any)["content"] != "一" || older["has_more"] != false {
		t.Fatalf("older page: %v", older)
	}
	for _, d := range append(data, d2...) {
		if d.(map[string]any)["content"] == "别人" {
			t.Fatal("another conversation leaked into the history")
		}
	}
	if code, _ := apiDo(t, srv, "GET", "/v1/history?limit=0", "secret", ""); code != 400 {
		t.Fatalf("limit=0 -> %d", code)
	}
	if code, _ := apiDo(t, srv, "GET", "/v1/history", "", ""); code != 401 {
		t.Fatalf("unauthenticated -> %d", code)
	}
}

func strconvID(v any) string { return strings.TrimSuffix(strings.TrimSpace(jsonNumber(v)), ".0") }

func jsonNumber(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestCommandRunsAndReturnsItsOutput(t *testing.T) {
	_, srv, st := newToolApp(t, &testutil.Chat{Replies: []string{"好"}}, nil, nil)
	code, out := apiDo(t, srv, "POST", "/v1/command", "secret", `{"text":"/help"}`)
	if code != 200 || !strings.Contains(out["text"].(string), "/memory") {
		t.Fatalf("%d %v", code, out)
	}
	if code, out = apiDo(t, srv, "POST", "/v1/command", "secret", `{"text":"/nonsense","chat":"alice"}`); code != 200 || !strings.Contains(out["text"].(string), "未知命令") {
		t.Fatalf("%d %v", code, out)
	}
	if code, _ = apiDo(t, srv, "POST", "/v1/command", "secret", `{"text":"hello"}`); code != 400 {
		t.Fatalf("not a command -> %d", code)
	}
	if code, _ = apiDo(t, srv, "POST", "/v1/command", "", `{"text":"/help"}`); code != 401 {
		t.Fatalf("unauthenticated -> %d", code)
	}
	if len(st.MessagesAfter(1, 0, 10)) != 0 {
		t.Fatal("commands are not conversation")
	}
}

func TestTaskAPICreateListUpdateAndTheRulesStillHold(t *testing.T) {
	_, srv, _ := newToolApp(t, &testutil.Chat{Replies: []string{"好"}}, nil, nil)
	code, out := apiDo(t, srv, "POST", "/v1/tasks?chat=alice", "secret", `{"title":"整理资料","steps":["收集","归档"],"report_every_minutes":30}`)
	if code != 201 || out["title"] != "整理资料" {
		t.Fatalf("%d %v", code, out)
	}
	id := strconvID(out["id"])
	if code, _ = apiDo(t, srv, "POST", "/v1/tasks?chat=alice", "secret", `{"title":""}`); code != 422 {
		t.Fatalf("empty title -> %d", code)
	}
	if code, _ = apiDo(t, srv, "POST", "/v1/tasks", "secret", `not json`); code != 400 {
		t.Fatalf("bad body -> %d", code)
	}

	// listed for alice, not for the default chat
	code, out = apiDo(t, srv, "GET", "/v1/tasks?chat=alice", "secret", "")
	if list, _ := out["data"].([]any); code != 200 || len(list) != 1 {
		t.Fatalf("%d %v", code, out)
	}
	if _, out = apiDo(t, srv, "GET", "/v1/tasks", "secret", ""); len(out["data"].([]any)) != 0 {
		t.Fatalf("other conversation sees it: %v", out)
	}
	if code, _ = apiDo(t, srv, "PATCH", "/v1/tasks/"+id, "secret", `{"note":"x"}`); code != 404 {
		t.Fatalf("other conversation can change it -> %d", code)
	}

	// the done-with-open-steps rule is the manager's, so the API cannot bypass it
	if code, out = apiDo(t, srv, "PATCH", "/v1/tasks/"+id+"?chat=alice", "secret", `{"status":"done"}`); code != 422 || out["error"] == nil {
		t.Fatalf("done with open steps -> %d %v", code, out)
	}
	if code, out = apiDo(t, srv, "PATCH", "/v1/tasks/"+id+"?chat=alice", "secret", `{"done_steps":[1,2],"status":"done","note":"完成"}`); code != 200 || out["status"] != "done" {
		t.Fatalf("%d %v", code, out)
	}
	if _, out = apiDo(t, srv, "GET", "/v1/tasks?chat=alice", "secret", ""); len(out["data"].([]any)) != 0 {
		t.Fatalf("closed task listed by default: %v", out)
	}
	if _, out = apiDo(t, srv, "GET", "/v1/tasks?chat=alice&closed=1", "secret", ""); len(out["data"].([]any)) != 1 {
		t.Fatalf("closed=1: %v", out)
	}
	if code, _ = apiDo(t, srv, "PATCH", "/v1/tasks/abc", "secret", `{}`); code != 400 {
		t.Fatalf("bad id -> %d", code)
	}
	if code, _ = apiDo(t, srv, "GET", "/v1/tasks", "", ""); code != 401 {
		t.Fatalf("unauthenticated -> %d", code)
	}
}

func TestNumericChatKeysAreTheConversationWithThatNumber(t *testing.T) {
	_, srv, st := newToolApp(t, &testutil.Chat{Replies: []string{"好"}}, nil, nil)
	s := openStream(t, srv, "?chat=42", nil)
	apiDo(t, srv, "POST", "/v1/messages?chat=42", "secret", `{"text":"来自外部的 Telegram 前端"}`)
	s.next()
	s.next()
	if got := st.MessagesAfter(42, 0, 10); len(got) != 2 {
		t.Fatalf("the conversation of Telegram chat 42 has %d messages", len(got))
	}
	// text keys still get their own (negative) conversations
	if got := st.MessagesAfter(-1, 0, 10); len(got) != 0 {
		t.Fatalf("%v", got)
	}
	if a, b := (&App{}).chatFor(httptest.NewRequest("GET", "/", nil), "-5"), (&App{}).chatFor(httptest.NewRequest("GET", "/", nil), "0"); a >= 0 || b >= 0 {
		t.Fatalf("only positive numbers are taken literally: %d %d", a, b)
	}
}
