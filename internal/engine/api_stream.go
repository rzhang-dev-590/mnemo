package engine

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The client API: any frontend (the built-in web page, a Telegram client, a script) sends a message and follows the
// turn as events, instead of waiting for one reply.
//
//	POST /v1/messages   {"text": "...", "chat": "<key>"?}  -> 202 at once; the turn runs on the server
//	GET  /v1/stream     text/event-stream of turn events for one conversation (?chat=<key> or X-Mnemo-Chat)
//
// Events carry a per-conversation sequence number (SSE id); a client that reconnects sends Last-Event-ID and gets
// what it missed. Turns started by anything else (Telegram, a scheduled trigger) appear on the same stream, which is
// what makes the conversation continuous across frontends.

const streamHeartbeat = 15 * time.Second

func (a *App) chatKey(r *http.Request, body string) int64 {
	if q := strings.TrimSpace(r.URL.Query().Get("chat")); q != "" {
		return a.chatFor(r, q)
	}
	return a.chatFor(r, body)
}

func (a *App) apiMessage(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text string `json:"text"`
		Chat string `json:"chat"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		apiError(w, 400, `body must be {"text": "...", "chat": "..."}`)
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		apiError(w, 400, "text is empty")
		return
	}
	chat := a.chatKey(r, req.Chat)
	writeJSON2(w, 202, map[string]any{"status": "accepted"})
	a.runAPITurn(chat, text, nil, false, "text")
}

// runAPITurn runs a turn for an API client in the background, in its conversation's order. Failures reach the client as
// an error event; files tools produce go to the outbox. kind says what the user sent (text, voice, image, file) for the
// plugins that listen to events.
func (a *App) runAPITurn(chat int64, text string, imgs []Image, voiceIn bool, kind string) {
	a.emit("user_message", chat, map[string]any{"kind": kind}) // before the chat lock: a long running turn must not delay it
	a.goBG(func() { a.apiTurn(chat, text, imgs, voiceIn) })
}

// apiTurn is runAPITurn in the foreground.
func (a *App) apiTurn(chat int64, text string, imgs []Image, voiceIn bool) {
	l := a.chatLock(chat)
	l.Lock()
	defer l.Unlock()
	a.touch(chat)
	defer a.touch(chat)
	replied := true // every path says something to the user (an error counts), except an empty model reply
	defer func() { a.emit("turn_done", chat, map[string]any{"origin": "user", "replied": replied}) }()
	r, err := a.RespondTools(a.bg, chat, text, imgs, TurnOpts{Outbox: true, Stream: true, Voice: a.tts != nil, Voiceover: a.voiceover(chat, text, voiceIn)})
	if err != nil {
		slog.Warn("API turn failed", "err", err)
		a.hub.publish(chat, TurnEvent{Kind: EvError, Text: truncate(err.Error(), 300)})
		return
	}
	replied = r.Text != "" || len(r.Files) > 0 || r.VoiceSent
}

func writeJSON2(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func (a *App) apiStream(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		apiError(w, 500, "streaming is not supported by this connection")
		return
	}
	chat := a.chatKey(r, "")
	var after int64
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		after, _ = strconv.ParseInt(v, 10, 64)
	} else if v := r.URL.Query().Get("after"); v != "" {
		after, _ = strconv.ParseInt(v, 10, 64)
	}
	replay, live, cancel := a.hub.subscribe(chat, after)
	defer cancel()
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	fmt.Fprint(w, ": ok\n\n")
	fl.Flush()
	send := func(e TurnEvent) bool {
		b, _ := json.Marshal(e)
		_, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.Seq, e.Kind, b)
		fl.Flush()
		return err == nil
	}
	for _, e := range replay {
		if !send(e) {
			return
		}
	}
	tick := time.NewTicker(streamHeartbeat)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case e, ok := <-live:
			if !ok { // dropped for being too slow, or shutting down: the client reconnects with Last-Event-ID
				return
			}
			if !send(e) {
				return
			}
		case <-tick.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			fl.Flush()
		}
	}
}
