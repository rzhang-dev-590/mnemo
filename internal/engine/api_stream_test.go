package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mnemo/internal/testutil"
)

type sseClient struct {
	t      *testing.T
	body   *bufio.Reader
	resp   *http.Response
	cancel context.CancelFunc
}

func openStream(t *testing.T, srv *httptest.Server, query string, hdr map[string]string) *sseClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/v1/stream"+query, nil)
	req.Header.Set("Authorization", "Bearer secret")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); resp.Body.Close() })
	return &sseClient{t: t, body: bufio.NewReader(resp.Body), resp: resp, cancel: cancel}
}

// next returns the next event, or fails after two seconds.
func (c *sseClient) next() TurnEvent {
	c.t.Helper()
	type res struct {
		e   TurnEvent
		err error
	}
	ch := make(chan res, 1)
	go func() {
		var data string
		for {
			line, err := c.body.ReadString('\n')
			if err != nil {
				ch <- res{err: err}
				return
			}
			line = strings.TrimRight(line, "\r\n")
			switch {
			case strings.HasPrefix(line, "data: "):
				data = strings.TrimPrefix(line, "data: ")
			case line == "" && data != "":
				var e TurnEvent
				err := json.Unmarshal([]byte(data), &e)
				ch <- res{e: e, err: err}
				return
			}
		}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			c.t.Fatal(r.err)
		}
		return r.e
	case <-time.After(2 * time.Second):
		c.t.Fatal("no event within 2s")
	}
	return TurnEvent{}
}

func postMessage(t *testing.T, srv *httptest.Server, body string) int {
	t.Helper()
	req, _ := http.NewRequest("POST", srv.URL+"/v1/messages", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestMessageIsFollowedOnTheStream(t *testing.T) {
	app, srv, st := newToolApp(t, &testutil.Chat{Replies: []string{"你好呀"}}, nil, nil)
	s := openStream(t, srv, "?chat=alice", nil)
	if code := postMessage(t, srv, `{"text":"在吗","chat":"alice"}`); code != 202 {
		t.Fatalf("status %d", code)
	}
	u, r := s.next(), s.next()
	if u.Kind != EvUser || u.Text != "在吗" || r.Kind != EvText || r.Text != "你好呀" || r.Seq != u.Seq+1 {
		t.Fatalf("got %+v then %+v", u, r)
	}
	app.Wait()
	if len(st.Unsummarized(app.chatFor(httptest.NewRequest("GET", "/?chat=alice", nil), "alice"))) != 2 {
		t.Fatal("the turn must be stored in the conversation like any other")
	}
}

// What another frontend does shows up on the stream: that is what makes the conversation shared.
func TestTelegramTurnAppearsOnTheDefaultStream(t *testing.T) {
	app, srv, _ := newToolApp(t, &testutil.Chat{Replies: []string{"嗯"}}, nil, nil)
	s := openStream(t, srv, "", nil) // no chat key: the shared default conversation (Telegram user 42)
	app.Handle(context.Background(), msg(42, "从 Telegram 发的"))
	if u := s.next(); u.Kind != EvUser || u.Text != "从 Telegram 发的" {
		t.Fatalf("%+v", u)
	}
	if r := s.next(); r.Kind != EvText || r.Text != "嗯" {
		t.Fatalf("%+v", r)
	}
}

func TestStreamReplaysMissedEventsAndIsolatesConversations(t *testing.T) {
	_, srv, _ := newToolApp(t, &testutil.Chat{Replies: []string{"一", "二"}}, nil, nil)
	first := openStream(t, srv, "?chat=a", nil)
	postMessage(t, srv, `{"text":"甲","chat":"a"}`)
	f1, f2 := first.next(), first.next()
	other := openStream(t, srv, "?chat=b", nil) // a different conversation sees nothing of it
	late := openStream(t, srv, "?chat=a", map[string]string{"Last-Event-ID": seqStr(f1.Seq)})
	if got := late.next(); got.Seq != f2.Seq || got.Text != "一" {
		t.Fatalf("replay after %d: %+v", f1.Seq, got)
	}
	postMessage(t, srv, `{"text":"乙","chat":"b"}`)
	if got := other.next(); got.Kind != EvUser || got.Text != "乙" {
		t.Fatalf("conversation b: %+v", got)
	}
}

func TestStreamAndMessagesNeedTheAPIKey(t *testing.T) {
	_, srv, _ := newToolApp(t, &testutil.Chat{}, nil, nil)
	for _, r := range []*http.Request{
		mustReq("GET", srv.URL+"/v1/stream", ""),
		mustReq("POST", srv.URL+"/v1/messages", `{"text":"x"}`),
	} {
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 401 {
			t.Fatalf("%s %s: %d", r.Method, r.URL.Path, resp.StatusCode)
		}
	}
	if code := postMessage(t, srv, `{"text":"  "}`); code != 400 {
		t.Fatalf("empty text: %d", code)
	}
}

func TestSlowSubscriberIsDroppedNotWaitedFor(t *testing.T) {
	h := newEventHub()
	_, live, cancel := h.subscribe(1, 0)
	defer cancel()
	for i := 0; i < hubBuffer+5; i++ { // nobody reads
		h.publish(1, TurnEvent{Kind: EvText})
	}
	n := 0
	for range live {
		n++
	}
	if n != hubBuffer {
		t.Fatalf("buffered %d, want %d then a closed channel", n, hubBuffer)
	}
	replay, _, c2 := h.subscribe(1, int64(hubBuffer))
	defer c2()
	if len(replay) != 5 {
		t.Fatalf("a reconnect from the last seen seq should replay the rest, got %d", len(replay))
	}
}

func mustReq(method, url, body string) *http.Request {
	r, _ := http.NewRequest(method, url, strings.NewReader(body))
	return r
}

func seqStr(n int64) string { b, _ := json.Marshal(n); return string(b) }
