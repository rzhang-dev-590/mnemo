package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"mnemo/internal/textutil"
)

// StreamCompleter is implemented by clients that can deliver the reply while it is being written.
type StreamCompleter interface {
	// CompleteStream behaves like CompleteTools, and additionally calls onText with every piece of reply text (not
	// reasoning) as it arrives. The returned Result is the complete, authoritative answer; the pieces are only a live
	// preview of it. When the backend cannot stream, the whole text arrives in one call at the end.
	CompleteStream(ctx context.Context, msgs []Message, tools json.RawMessage, temperature float64, onText func(string)) (Result, error)
}

// CompleteStream streams the completion over SSE. Any failure before or during the stream falls back to one ordinary
// request (which has the retries and the chat-template workaround), so streaming never makes a turn less reliable.
func (c *Client) CompleteStream(ctx context.Context, msgs []Message, tools json.RawMessage, temperature float64, onText func(string)) (Result, error) {
	if onText == nil {
		return c.chat(ctx, msgs, tools, temperature)
	}
	if c.midSystemAsUser.Load() {
		msgs, _ = demoteMidSystem(msgs)
	}
	res, u, err := c.streamOnce(ctx, msgs, tools, temperature, onText)
	if err != nil {
		if ctx.Err() != nil {
			return Result{}, err
		}
		r, err2 := c.chat(ctx, msgs, tools, temperature)
		if err2 == nil && r.Text != "" {
			onText(r.Text)
		}
		return r, err2
	}
	c.reportUsage(ctx, u)
	return res, nil
}

func (c *Client) streamOnce(ctx context.Context, msgs []Message, tools json.RawMessage, temperature float64, onText func(string)) (Result, Usage, error) {
	payload := map[string]any{
		"model": c.EP.Model, "messages": msgs, "temperature": temperature, "stream": true,
		"stream_options": map[string]any{"include_usage": true},
	}
	for k, v := range c.EP.ExtraBody {
		payload[k] = v
	}
	if len(tools) > 0 {
		payload["tools"] = tools
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return Result{}, Usage{}, err
	}
	hc := c.HC
	if hc == nil {
		hc = http.DefaultClient
	}
	timeout := c.EP.Timeout
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, c.EP.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return Result{}, Usage{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if c.EP.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.EP.APIKey)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return Result{}, Usage{}, &netError{err}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return Result{}, Usage{}, &HTTPError{Status: resp.StatusCode, Body: string(b)}
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		return Result{}, Usage{}, errors.New("backend did not stream")
	}

	var text, reasoning strings.Builder
	type callAcc struct{ id, typ, name, args strings.Builder }
	var calls []*callAcc
	var usage Usage
	done := false
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			done = true
			break
		}
		var ch struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Type     string `json:"type"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *usageWire `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &ch); err != nil {
			return Result{}, Usage{}, err
		}
		if ch.Usage != nil {
			usage = ch.Usage.convert()
		}
		for _, choice := range ch.Choices {
			d := choice.Delta
			reasoning.WriteString(d.ReasoningContent)
			if d.Content != "" {
				text.WriteString(d.Content)
				onText(d.Content)
			}
			for _, tc := range d.ToolCalls {
				for len(calls) <= tc.Index {
					calls = append(calls, &callAcc{})
				}
				a := calls[tc.Index]
				if tc.ID != "" {
					a.id.WriteString(tc.ID)
				}
				if tc.Type != "" {
					a.typ.WriteString(tc.Type)
				}
				a.name.WriteString(tc.Function.Name)
				a.args.WriteString(tc.Function.Arguments)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return Result{}, Usage{}, &netError{err}
	}
	if !done && text.Len() == 0 && len(calls) == 0 {
		return Result{}, Usage{}, errors.New("stream ended without data")
	}
	r := Result{Text: textutil.StripThink(text.String()), Reasoning: reasoning.String()}
	if len(calls) > 0 {
		type fn struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}
		type call struct {
			ID       string `json:"id"`
			Type     string `json:"type"`
			Function fn     `json:"function"`
		}
		out := make([]call, 0, len(calls))
		for _, a := range calls {
			typ := a.typ.String()
			if typ == "" {
				typ = "function"
			}
			out = append(out, call{ID: a.id.String(), Type: typ, Function: fn{Name: a.name.String(), Arguments: a.args.String()}})
		}
		r.ToolCalls, _ = json.Marshal(out)
	}
	return r, usage, nil
}
