package engine

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

// GET /v1/history?chat=<key>&before=<message id>&limit=50
//
// The conversation as stored, newest page first: pass the smallest id you have as `before` to page back. Messages that
// were folded into the summary are still here; the log is never trimmed.
func (a *App) apiHistory(w http.ResponseWriter, r *http.Request) {
	chat := a.chatKey(r, "")
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			apiError(w, 400, "limit must be a positive number")
			return
		}
		limit = min(n, 200)
	}
	var before int64
	if v := r.URL.Query().Get("before"); v != "" {
		var err error
		if before, err = strconv.ParseInt(v, 10, 64); err != nil || before < 0 {
			apiError(w, 400, "before must be a message id")
			return
		}
	}
	msgs, more := a.st.MessagesBefore(chat, before, limit)
	out := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, map[string]any{"id": m.ID, "role": m.Role, "content": m.Content, "ts": m.TS})
	}
	writeJSON(w, map[string]any{"data": out, "has_more": more})
}

// POST /v1/command {"text": "/status", "chat": "<key>"?}
//
// Runs a chat command (the same ones Telegram has: /memory, /status, /reset, ...) and answers with its output as
// text. It waits for the conversation's turn in progress, like any other message does.
func (a *App) apiCommand(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text string `json:"text"`
		Chat string `json:"chat"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		apiError(w, 400, `body must be {"text": "/status", "chat": "..."}`)
		return
	}
	text := strings.TrimSpace(req.Text)
	if !strings.HasPrefix(text, "/") {
		apiError(w, 400, "text must be a command starting with /")
		return
	}
	chat := a.chatKey(r, req.Chat)
	l := a.chatLock(chat)
	l.Lock()
	defer l.Unlock()
	a.touch(chat)
	defer a.touch(chat)
	var out []string
	a.runCommand(r.Context(), chat, text, func(s string) { out = append(out, s) })
	writeJSON(w, map[string]any{"text": strings.Join(out, "\n\n")})
}
