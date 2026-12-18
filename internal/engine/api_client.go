package engine

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"mnemo/internal/store"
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
	a.emit("user_message", chat, map[string]any{"kind": "command"})
	l := a.chatLock(chat)
	l.Lock()
	defer l.Unlock()
	a.touch(chat)
	defer a.touch(chat)
	var out []string
	a.runCommand(r.Context(), chat, text, func(s string) { out = append(out, s) })
	writeJSON(w, map[string]any{"text": strings.Join(out, "\n\n")})
}

// GET /v1/tasks?chat=<key>&closed=1   list a conversation's tasks (open and blocked ones; all with closed=1)
// POST /v1/tasks                       {"title","goal"?,"steps"?,"report_every_minutes"?}: create one
// PATCH /v1/tasks/{id}                 {"status"?,"note"?,"add_steps"?,"done_steps"?,"report_every_minutes"?}: change one
//
// The same rules as for the model's task_* tools apply: they are enforced by the task manager, so a refused change
// comes back as 422 with the reason.
func (a *App) apiTasks(w http.ResponseWriter, r *http.Request) {
	chat := a.chatKey(r, "")
	list := a.tasks.List(chat, r.URL.Query().Get("closed") == "1")
	if list == nil {
		list = []store.Task{}
	}
	writeJSON(w, map[string]any{"data": list})
}

func (a *App) apiTaskCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title string   `json:"title"`
		Goal  string   `json:"goal"`
		Steps []string `json:"steps"`
		Every int      `json:"report_every_minutes"`
		Chat  string   `json:"chat"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		apiError(w, 400, `body must be {"title": "...", "steps": ["..."]}`)
		return
	}
	t, err := a.tasks.Create(a.chatKey(r, req.Chat), req.Title, req.Goal, req.Steps, req.Every)
	if err != nil {
		apiError(w, 422, err.Error())
		return
	}
	writeJSON2(w, 201, t)
}

func (a *App) apiTaskUpdate(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		apiError(w, 400, "task id must be a number")
		return
	}
	var u store.TaskUpdate
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&u); err != nil {
		apiError(w, 400, "body must be a JSON object of changes")
		return
	}
	chat := a.chatKey(r, "")
	if _, ok := a.tasks.Get(chat, id); !ok {
		apiError(w, 404, "no such task in this conversation")
		return
	}
	t, err := a.tasks.Update(chat, id, u)
	if err != nil {
		apiError(w, 422, err.Error())
		return
	}
	writeJSON(w, t)
}

// GET /v1/commands: the chat commands a client can offer as a menu (POST /v1/command runs one).
func (a *App) apiCommands(w http.ResponseWriter, r *http.Request) {
	type cmd struct {
		Command     string `json:"command"`
		Description string `json:"description"`
	}
	list := make([]cmd, 0, len(commandMenu))
	for _, c := range commandMenu {
		list = append(list, cmd{c.Command, c.Description})
	}
	writeJSON(w, map[string]any{"data": list})
}
