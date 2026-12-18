// Package client is a Go client of mnemo's HTTP client API (see the README, "Client API"). It is what a frontend
// bridge (Telegram, Discord, QQ, a CLI ...) is built on: send messages, files and commands as a user, and follow a
// conversation's event stream. It imports nothing from the rest of mnemo, so a bridge can be copied out of this
// repository with it.
package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client talks to one mnemo server.
type Client struct {
	Base string // e.g. http://127.0.0.1:8080
	Key  string
	HC   *http.Client // no overall timeout: the event stream is long-lived
}

// Event is one entry of GET /v1/stream; only the fields a frontend needs.
type Event struct {
	Seq       int64  `json:"seq"`
	Kind      string `json:"kind"`
	Text      string `json:"text"`
	Name      string `json:"name"`
	Mime      string `json:"mime"`
	FileID    string `json:"file_id"`
	Voice     bool   `json:"voice"`
	Spoken    bool   `json:"spoken"`
	VoiceOnly bool   `json:"voice_only"`
}

func (a *Client) client() *http.Client {
	if a.HC != nil {
		return a.HC
	}
	return http.DefaultClient
}

func (a *Client) req(ctx context.Context, method, path string, chat int64, body io.Reader, ctype string) (*http.Request, error) {
	u := strings.TrimRight(a.Base, "/") + path
	if chat != 0 {
		sep := "?"
		if strings.Contains(u, "?") {
			sep = "&"
		}
		u += sep + "chat=" + url.QueryEscape(strconv.FormatInt(chat, 10))
	}
	r, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	r.Header.Set("Authorization", "Bearer "+a.Key)
	if ctype != "" {
		r.Header.Set("Content-Type", ctype)
	}
	return r, nil
}

// do sends a request with a timeout and returns the body. A non-2xx answer becomes an error carrying the server's
// message, which is written for the user ("当前没有启用读图后端…") and is shown as is.
func (a *Client) do(r *http.Request, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	resp, err := a.client().Do(r.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("连不上 mnemo：%w", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil && e.Error.Message != "" {
			return nil, errors.New(e.Error.Message)
		}
		return nil, fmt.Errorf("mnemo 返回 HTTP %d", resp.StatusCode)
	}
	return b, nil
}

// Message sends text as the user; the turn runs on the server and its events arrive on the stream.
func (a *Client) Message(ctx context.Context, chat int64, text string) error {
	b, _ := json.Marshal(map[string]string{"text": text})
	r, err := a.req(ctx, http.MethodPost, "/v1/messages", chat, bytes.NewReader(b), "application/json")
	if err != nil {
		return err
	}
	_, err = a.do(r, 30*time.Second)
	return err
}

// Command runs a chat command (/status, /memory ...) and returns its output.
func (a *Client) Command(ctx context.Context, chat int64, text string) (string, error) {
	b, _ := json.Marshal(map[string]string{"text": text})
	r, err := a.req(ctx, http.MethodPost, "/v1/command", chat, bytes.NewReader(b), "application/json")
	if err != nil {
		return "", err
	}
	out, err := a.do(r, 10*time.Minute) // /consolidate and /reembed can take a while
	if err != nil {
		return "", err
	}
	var v struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return "", err
	}
	return v.Text, nil
}

// Upload sends a file (an image, a document or a recording) with an optional caption. For a recording, heard is what
// the server transcribed.
func (a *Client) Upload(ctx context.Context, chat int64, name, mime string, data []byte, caption string) (heard string, err error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, name))
	if mime != "" {
		h.Set("Content-Type", mime)
	}
	pw, _ := mw.CreatePart(h)
	pw.Write(data)
	if caption != "" {
		mw.WriteField("text", caption)
	}
	mw.Close()
	r, err := a.req(ctx, http.MethodPost, "/v1/files", chat, &buf, mw.FormDataContentType())
	if err != nil {
		return "", err
	}
	out, err := a.do(r, 2*time.Minute) // a recording is transcribed before the server answers
	if err != nil {
		return "", err
	}
	var v struct {
		Heard string `json:"heard"`
	}
	_ = json.Unmarshal(out, &v)
	return v.Heard, nil
}

// Command is one entry of GET /v1/commands: a chat command and what it does.
type Command struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

// Commands lists the server's chat commands (for a platform's command menu or help text).
func (a *Client) Commands(ctx context.Context) ([]Command, error) {
	r, err := a.req(ctx, http.MethodGet, "/v1/commands", 0, nil, "")
	if err != nil {
		return nil, err
	}
	out, err := a.do(r, 15*time.Second)
	if err != nil {
		return nil, err
	}
	var v struct {
		Data []Command `json:"data"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, err
	}
	return v.Data, nil
}

// File downloads a file a tool or the speech synthesizer produced.
func (a *Client) File(ctx context.Context, id string) ([]byte, error) {
	r, err := a.req(ctx, http.MethodGet, "/v1/files/"+url.PathEscape(id), 0, nil, "")
	if err != nil {
		return nil, err
	}
	return a.do(r, 2*time.Minute)
}

// Stream follows one conversation's events until the connection ends. after is the last event id already seen
// (use MaxAfter on the first connection to skip the backlog). fn gets every event, in order; its returned id is what
// to pass as after next time.
const MaxAfter = 9007199254740991

func (a *Client) Stream(ctx context.Context, chat int64, after int64, fn func(Event)) (last int64, err error) {
	last = after
	r, err := a.req(ctx, http.MethodGet, "/v1/stream?after="+strconv.FormatInt(after, 10), chat, nil, "")
	if err != nil {
		return last, err
	}
	r.Header.Set("Accept", "text/event-stream")
	resp, err := a.client().Do(r)
	if err != nil {
		return last, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return last, fmt.Errorf("stream: HTTP %d", resp.StatusCode)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") { // ids, event names, comments and blank lines carry nothing the data does not
			continue
		}
		var e Event
		if json.Unmarshal([]byte(line[len("data: "):]), &e) != nil {
			continue
		}
		last = e.Seq // not compared with the previous one: a restarted server counts from 1 again
		fn(e)
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil {
		return last, err
	}
	return last, ctx.Err()
}

// Follow keeps one conversation's event stream open until ctx ends, resuming after a drop from the last event seen
// and backing off between attempts. It starts at the present: events from before the first connection are not
// delivered. fn runs on the stream's goroutine and should be quick.
func (a *Client) Follow(ctx context.Context, chat int64, fn func(Event)) {
	after, wait := int64(MaxAfter), time.Second
	for ctx.Err() == nil {
		start := time.Now()
		last, err := a.Stream(ctx, chat, after, fn)
		after = last
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > 30*time.Second {
			wait = time.Second // it was healthy for a while
		}
		slog.Warn("event stream ended, reconnecting", "chat", chat, "err", err, "in", wait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, 30*time.Second)
	}
}
