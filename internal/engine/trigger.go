package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

const (
	triggerMaxPrompt = 4000
	triggerMaxLabel  = 60
	triggerTimeout   = 10 * time.Minute
)

// apiTrigger starts a turn on behalf of something other than the user (a scheduler plugin, cron, a script):
// POST /v1/trigger {"prompt": "...", "label": "晨报", "chat": 123 | "<key>"}. It answers 202 at once.
//
// The conversation is a number (a conversation ID: the one a plugin was given as "chat", negative for text keys) or a string key (also ?chat= or X-Mnemo-Chat),
// or the default one. Either way the turn's events appear on GET /v1/stream and files wait in the outbox for
// GET /v1/files/{id}, exactly like a turn the client started itself; every frontend following that conversation sees them.
func (a *App) apiTrigger(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Prompt string          `json:"prompt"`
		Label  string          `json:"label"`
		Chat   json.RawMessage `json:"chat"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		apiError(w, 400, "body must be {\"prompt\": \"...\", \"label\": \"...\"}")
		return
	}
	req.Prompt, req.Label = strings.TrimSpace(req.Prompt), strings.TrimSpace(req.Label)
	switch {
	case req.Prompt == "":
		apiError(w, 400, "prompt is empty")
		return
	case len([]rune(req.Prompt)) > triggerMaxPrompt:
		apiError(w, 400, fmt.Sprintf("prompt is longer than %d characters", triggerMaxPrompt))
		return
	}
	var chat int64
	var key string
	switch raw := strings.TrimSpace(string(req.Chat)); {
	case raw == "" || raw == "null":
		chat = a.chatKey(r, "") // ?chat= or the header, else the default conversation
	case json.Unmarshal(req.Chat, &chat) == nil:
		// a conversation number, taken literally: also a negative one, which is what a text key such as the web page's maps to
	case json.Unmarshal(req.Chat, &key) == nil:
		chat = a.chatKey(r, key)
	default:
		apiError(w, 400, `"chat" must be a conversation number or a conversation key`)
		return
	}
	if req.Label == "" {
		req.Label = "定时任务"
	}
	label := truncate(strings.ReplaceAll(req.Label, "\n", " "), triggerMaxLabel)
	slog.Info("scheduled task accepted", "label", label, "chat", chat)
	a.goBG(func() { a.runScheduledAPI(chat, label, req.Prompt) })
	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, map[string]string{"status": "accepted"})
}

// scheduledInstruction is what the model is shown for a scheduled turn; it is never stored as something the user said.
func scheduledInstruction(label, prompt string) string {
	return fmt.Sprintf("[定时任务「%s」到点了。这是用户事先设好的任务，不是用户刚刚发来的消息。请直接完成它，像平时聊天一样把结果发给用户；"+
		"不要说“收到任务”之类的话，也不要把这段说明复述出来。]\n%s", label, prompt)
}

// runScheduledAPI runs a scheduled turn in an API conversation. Nothing is sent anywhere: the events (including text
// and files) reach whoever follows the conversation's stream, now or later through Last-Event-ID.
func (a *App) runScheduledAPI(chat int64, label, prompt string) {
	a.runScheduledAPIText(chat, label, scheduledInstruction(label, prompt))
}

func (a *App) runScheduledAPIText(chat int64, label, instruction string) {
	l := a.chatLock(chat)
	l.Lock()
	defer l.Unlock()
	a.touch(chat)
	defer a.touch(chat)
	defer a.emit("turn_done", chat, map[string]any{"origin": "scheduled", "replied": true}) // a failure notice is an answer too
	ctx, cancel := context.WithTimeout(a.bg, triggerTimeout)
	defer cancel()
	r, err := a.RespondTools(ctx, chat, "", nil, TurnOpts{Instruction: instruction, Outbox: true, Stream: true, Voice: a.tts != nil})
	if err != nil {
		slog.Warn("scheduled turn failed", "label", label, "err", err)
		a.hub.publish(chat, TurnEvent{Kind: EvError, Text: fmt.Sprintf("定时任务「%s」没有成功：%s", label, truncate(err.Error(), 200))})
		return
	}
	if strings.TrimSpace(r.Text) == "" && len(r.Files) == 0 && !r.VoiceSent {
		a.hub.publish(chat, TurnEvent{Kind: EvNotice, Text: fmt.Sprintf("定时任务「%s」跑完了，但模型没有给出任何内容。", label)})
	}
	slog.Info("scheduled task finished", "label", label, "chars", len([]rune(r.Text)), "files", len(r.Files))
}
