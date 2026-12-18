// Package tgbridge is a Telegram frontend that lives outside the engine: it long-polls the Bot API, forwards what the
// user sends to a mnemo server over its client API, and turns the server's event stream back into Telegram messages.
// It knows nothing about memory, models or tools, and mnemo knows nothing about Telegram.
package tgbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	"mnemo/internal/telegram"
)

// API is a client of mnemo's HTTP API (see the README, "Client API").
type API struct {
	Base string // e.g. http://127.0.0.1:8080
	Key  string
	HC   *http.Client // no overall timeout: the event stream is long-lived
}

// Event is one entry of GET /v1/stream; only the fields this frontend uses.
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

func (a *API) client() *http.Client {
	if a.HC != nil {
		return a.HC
	}
	return http.DefaultClient
}

func (a *API) req(ctx context.Context, method, path string, chat int64, body io.Reader, ctype string) (*http.Request, error) {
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
func (a *API) do(r *http.Request, timeout time.Duration) ([]byte, error) {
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
func (a *API) Message(ctx context.Context, chat int64, text string) error {
	b, _ := json.Marshal(map[string]string{"text": text})
	r, err := a.req(ctx, http.MethodPost, "/v1/messages", chat, bytes.NewReader(b), "application/json")
	if err != nil {
		return err
	}
	_, err = a.do(r, 30*time.Second)
	return err
}

// Command runs a chat command (/status, /memory ...) and returns its output.
func (a *API) Command(ctx context.Context, chat int64, text string) (string, error) {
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
func (a *API) Upload(ctx context.Context, chat int64, name, mime string, data []byte, caption string) (heard string, err error) {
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

// Commands lists the chat commands for the Telegram menu.
func (a *API) Commands(ctx context.Context) ([]telegram.BotCommand, error) {
	r, err := a.req(ctx, http.MethodGet, "/v1/commands", 0, nil, "")
	if err != nil {
		return nil, err
	}
	out, err := a.do(r, 15*time.Second)
	if err != nil {
		return nil, err
	}
	var v struct {
		Data []telegram.BotCommand `json:"data"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, err
	}
	return v.Data, nil
}

// File downloads a file a tool or the speech synthesizer produced.
func (a *API) File(ctx context.Context, id string) ([]byte, error) {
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

func (a *API) Stream(ctx context.Context, chat int64, after int64, fn func(Event)) (last int64, err error) {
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
