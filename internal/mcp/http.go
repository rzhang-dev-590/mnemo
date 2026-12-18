package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// httpT is the Streamable HTTP transport: every message is a POST, and the answer is either one JSON document or an
// event stream that carries the answer (and possibly other messages) before it ends.
type httpT struct {
	url     string
	headers map[string]string
	hc      *http.Client

	mu      sync.Mutex
	session string
	proto   string // negotiated protocol version, sent on every request after initialize
	next    int64
	dead    bool
}

func newHTTP(s Server, getenv func(string) (string, bool), hc *http.Client) (*httpT, error) {
	u, err := expand(s.URL, getenv)
	if err != nil {
		return nil, err
	}
	h := map[string]string{}
	for k, v := range s.Headers {
		ev, err := expand(v, getenv)
		if err != nil {
			return nil, fmt.Errorf("header %s: %w", k, err)
		}
		h[k] = ev
	}
	if hc == nil {
		hc = &http.Client{} // no overall timeout: an event stream may legitimately stay open; the context bounds each call
	}
	return &httpT{url: u, headers: h, hc: hc}, nil
}

func (t *httpT) alive() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.dead
}

func (t *httpT) setProtocol(v string) {
	t.mu.Lock()
	t.proto = v
	t.mu.Unlock()
}

func (t *httpT) post(ctx context.Context, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	t.mu.Lock()
	if t.session != "" {
		req.Header.Set("Mcp-Session-Id", t.session)
	}
	if t.proto != "" {
		req.Header.Set("MCP-Protocol-Version", t.proto)
	}
	t.mu.Unlock()
	return t.hc.Do(req)
}

// check turns an unsuccessful HTTP answer into an error.
func (t *httpT) check(resp *http.Response) error {
	if resp.StatusCode/100 == 2 {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	t.mu.Lock()
	hadSession := t.session != ""
	if resp.StatusCode == http.StatusNotFound && hadSession {
		t.dead = true
	}
	t.mu.Unlock()
	if resp.StatusCode == http.StatusNotFound && hadSession {
		return errSessionExpired
	}
	msg := strings.TrimSpace(string(b))
	if len(msg) > 200 {
		msg = msg[:200]
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("HTTP %d: the server refused the credentials (check the headers in mcp.json) %s", resp.StatusCode, msg)
	}
	return fmt.Errorf("HTTP %d %s", resp.StatusCode, msg)
}

func (t *httpT) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	t.mu.Lock()
	if t.dead {
		t.mu.Unlock()
		return nil, errSessionExpired
	}
	t.next++
	id := t.next
	t.mu.Unlock()
	p, _ := json.Marshal(params)
	if params == nil {
		p = nil
	}
	idRaw := json.RawMessage(strconv.FormatInt(id, 10))
	body, _ := json.Marshal(rpcMsg{JSONRPC: "2.0", ID: idRaw, Method: method, Params: p})
	resp, err := t.post(ctx, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if err := t.check(resp); err != nil {
		return nil, err
	}
	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		t.mu.Lock()
		t.session = sid
		t.mu.Unlock()
	}
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch mt {
	case "text/event-stream":
		return t.readStream(ctx, resp.Body, string(idRaw))
	default: // application/json (or a server that forgot the header)
		b, err := io.ReadAll(io.LimitReader(resp.Body, maxLine+1))
		if err != nil {
			return nil, err
		}
		var m rpcMsg
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, fmt.Errorf("the server answered with something that is not JSON-RPC")
		}
		if m.Error != nil {
			return nil, m.Error
		}
		return m.Result, nil
	}
}

// readStream reads server-sent events until the answer to request id arrives. Requests the server makes on the way
// (ping) are answered with a separate POST.
func (t *httpT) readStream(ctx context.Context, r io.Reader, id string) (json.RawMessage, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var data strings.Builder
	flush := func() (json.RawMessage, bool, error) {
		if data.Len() == 0 {
			return nil, false, nil
		}
		raw := data.String()
		data.Reset()
		var m rpcMsg
		if json.Unmarshal([]byte(raw), &m) != nil {
			return nil, false, nil
		}
		switch {
		case m.isRequest():
			rep := replyTo(&m)
			b, _ := json.Marshal(rep)
			if resp, err := t.post(ctx, b); err == nil {
				resp.Body.Close()
			}
		case m.isResponse() && string(m.ID) == id:
			if m.Error != nil {
				return nil, true, m.Error
			}
			return m.Result, true, nil
		}
		return nil, false, nil
	}
	for {
		line, err := br.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "": // end of an event
			if res, ok, ferr := flush(); ok {
				return res, ferr
			}
		case strings.HasPrefix(line, "data:"):
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
		if err != nil {
			if res, ok, ferr := flush(); ok {
				return res, ferr
			}
			if err == io.EOF {
				return nil, errors.New("the event stream ended before the server answered")
			}
			return nil, err
		}
	}
}

func (t *httpT) notify(ctx context.Context, method string, params any) error {
	p, _ := json.Marshal(params)
	if params == nil {
		p = nil
	}
	body, _ := json.Marshal(rpcMsg{JSONRPC: "2.0", Method: method, Params: p})
	resp, err := t.post(ctx, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return t.check(resp)
}

func (t *httpT) close() {
	t.mu.Lock()
	sid := t.session
	t.dead = true
	t.mu.Unlock()
	if sid == "" {
		return
	}
	req, err := http.NewRequest(http.MethodDelete, t.url, nil)
	if err != nil {
		return
	}
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Mcp-Session-Id", sid)
	if resp, err := t.hc.Do(req); err == nil { // best effort: a server may answer 405 (it does not let clients end sessions)
		resp.Body.Close()
	}
}
