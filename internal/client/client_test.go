package client

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRequestsCarryKeyChatAndServerErrors(t *testing.T) {
	var gotAuth, gotQuery, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotQuery = r.Header.Get("Authorization"), r.URL.RawQuery
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		switch r.URL.Path {
		case "/v1/messages":
			w.WriteHeader(202)
			w.Write([]byte(`{"status":"accepted"}`))
		case "/v1/command":
			w.Write([]byte(`{"text":"ok"}`))
		case "/v1/commands":
			w.Write([]byte(`{"data":[{"command":"help","description":"帮助"}]}`))
		default:
			w.WriteHeader(409)
			w.Write([]byte(`{"error":{"message":"没有启用语音识别"}}`))
		}
	}))
	defer srv.Close()
	c := &Client{Base: srv.URL + "/", Key: "k"}
	ctx := context.Background()
	if err := c.Message(ctx, 42, "hi"); err != nil || gotAuth != "Bearer k" || gotQuery != "chat=42" || !strings.Contains(gotBody, `"hi"`) {
		t.Fatalf("%v %q %q %q", err, gotAuth, gotQuery, gotBody)
	}
	if out, err := c.Command(ctx, 42, "/status"); err != nil || out != "ok" {
		t.Fatalf("%q %v", out, err)
	}
	if cmds, err := c.Commands(ctx); err != nil || len(cmds) != 1 || cmds[0].Command != "help" {
		t.Fatalf("%v %v", cmds, err)
	}
	if _, err := c.Upload(ctx, 42, "a.ogg", "audio/ogg", []byte("x"), ""); err == nil || err.Error() != "没有启用语音识别" {
		t.Fatalf("server message must be passed on as is, got %v", err)
	}
}

func TestFollowResumesAfterTheLastEventSeen(t *testing.T) {
	var conns atomic.Int32
	var afters = make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := conns.Add(1)
		afters <- r.URL.Query().Get("after")
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			fmt.Fprint(w, "id: 5\ndata: {\"seq\":5,\"kind\":\"text\",\"text\":\"一\"}\n\n")
			return // the connection drops
		}
		fmt.Fprint(w, "data: {\"seq\":6,\"kind\":\"text\",\"text\":\"二\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got := make(chan string, 4)
	go (&Client{Base: srv.URL, Key: "k"}).Follow(ctx, 1, func(e Event) { got <- e.Text })
	if a, b := <-got, <-got; a != "一" || b != "二" {
		t.Fatalf("%q %q", a, b)
	}
	if first, second := <-afters, <-afters; first != fmt.Sprint(MaxAfter) || second != "5" {
		t.Fatalf("after=%q then %q: the first connection skips the backlog, the second resumes", first, second)
	}
}
