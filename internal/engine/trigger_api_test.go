package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mnemo/internal/testutil"
)

func TestTriggerForAnAPIConversationShowsUpOnItsStream(t *testing.T) {
	app, srv, st := newToolApp(t, &testutil.Chat{Replies: []string{"早安，今天三件事。"}}, nil, nil)
	s := openStream(t, srv, "?chat=alice", nil)
	if r := triggerPost(t, srv, "secret", `{"prompt":"给我晨报","label":"晨报","chat":"alice"}`); r.StatusCode != 202 {
		t.Fatalf("status %d", r.StatusCode)
	}
	e := s.next()
	app.Wait()
	if e.Kind != EvText || e.Text != "早安，今天三件事。" {
		t.Fatalf("event: %+v", e) // a scheduled turn has no user message, so the reply is the first event
	}
	chat := app.chatFor(httpReq("/?chat=alice"), "alice")
	var user, assistant int
	for _, m := range st.MessagesAfter(chat, 0, 100) {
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

func TestTriggerChatKeyCanComeFromHeaderAndBadTypesAreRejected(t *testing.T) {
	app, srv, _ := newToolApp(t, &testutil.Chat{Replies: []string{"好"}}, nil, nil)
	s := openStream(t, srv, "", map[string]string{"X-Mnemo-Chat": "bob"})
	req, _ := http.NewRequest("POST", srv.URL+"/v1/trigger", strings.NewReader(`{"prompt":"x"}`))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("X-Mnemo-Chat", "bob")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 202 {
		t.Fatalf("%v %v", resp, err)
	}
	if e := s.next(); e.Kind != EvText || e.Text != "好" {
		t.Fatalf("%+v", e)
	}
	app.Wait()
	if r := triggerPost(t, srv, "secret", `{"prompt":"x","chat":{"a":1}}`); r.StatusCode != 400 {
		t.Fatalf("status %d", r.StatusCode)
	}
}

func httpReq(path string) *http.Request { return httptest.NewRequest("GET", path, nil) }

// A plugin is told a conversation's number (negative for a text key such as the web page's) and sends it back to
// POST /v1/trigger as a plain JSON number: the turn must land in that same conversation, not in the default one.
func TestTriggerWithTheNumberOfATextKeyedConversationReachesIt(t *testing.T) {
	app, srv, _ := newToolApp(t, &testutil.Chat{Replies: []string{"晨报来了"}}, nil, nil)
	n := app.chatFor(httpReq("/?chat=web"), "web")
	if n >= 0 {
		t.Fatalf("a text key should map to a negative number, got %d", n)
	}
	s := openStream(t, srv, "?chat=web", nil)
	if r := triggerPost(t, srv, "secret", fmt.Sprintf(`{"prompt":"晨报","label":"晨报","chat":%d}`, n)); r.StatusCode != 202 {
		t.Fatalf("status %d", r.StatusCode)
	}
	e := s.next()
	app.Wait()
	if e.Kind != EvText || e.Text != "晨报来了" {
		t.Fatalf("event: %+v", e)
	}
}
