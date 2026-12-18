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
	// Tool-call fragments are merged generically: fields this client does not know about (Gemini's thought signature
	// under extra_content, for one) must go back to the backend unchanged with the next request.
	type callAcc struct {
		extra map[string]json.RawMessage // everything but index, id, type, function
		id    strings.Builder
		typ   strings.Builder
		name  strings.Builder
		args  strings.Builder
		fx    map[string]json.RawMessage // unknown keys of "function"
	}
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
					Content          string            `json:"content"`
					ReasoningContent string            `json:"reasoning_content"`
					ToolCalls        []json.RawMessage `json:"tool_calls"`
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
			for _, raw := range d.ToolCalls {
				var frag map[string]json.RawMessage
				if json.Unmarshal(raw, &frag) != nil {
					return Result{}, Usage{}, errors.New("malformed tool call fragment")
				}
				// Which call is this? By "index" when the backend sends one; otherwise a fragment with an id starts a
				// new call and one without continues the last.
				idx := -1
				if v, ok := frag["index"]; ok {
					var n int
					if json.Unmarshal(v, &n) == nil && n >= 0 && n < 128 {
						idx = n
					}
				}
				var id string
				json.Unmarshal(frag["id"], &id)
				if idx < 0 {
					if id != "" || len(calls) == 0 {
						idx = len(calls)
					} else {
						idx = len(calls) - 1
					}
				}
				for len(calls) <= idx {
					calls = append(calls, &callAcc{extra: map[string]json.RawMessage{}, fx: map[string]json.RawMessage{}})
				}
				a := calls[idx]
				for k, v := range frag {
					switch k {
					case "index":
					case "id":
						a.id.WriteString(id)
					case "type":
						var t string
						json.Unmarshal(v, &t)
						a.typ.WriteString(t)
					case "function":
						var fn map[string]json.RawMessage
						if json.Unmarshal(v, &fn) != nil {
							continue
						}
						for fk, fv := range fn {
							var str string
							switch fk {
							case "name":
								json.Unmarshal(fv, &str)
								a.name.WriteString(str)
							case "arguments":
								json.Unmarshal(fv, &str)
								a.args.WriteString(str)
							default:
								a.fx[fk] = fv
							}
						}
					default:
						a.extra[k] = v
					}
				}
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
		out := make([]map[string]any, 0, len(calls))
		for _, a := range calls {
			typ := a.typ.String()
			if typ == "" {
				typ = "function"
			}
			fn := map[string]any{"name": a.name.String(), "arguments": a.args.String()}
			for k, v := range a.fx {
				fn[k] = v
			}
			call := map[string]any{"id": a.id.String(), "type": typ, "function": fn}
			for k, v := range a.extra {
				call[k] = v
			}
			out = append(out, call)
		}
		r.ToolCalls, _ = json.Marshal(out)
	}
	return r, usage, nil
}
