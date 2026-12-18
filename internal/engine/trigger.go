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
// Where the result goes depends on the conversation. A number (or no "chat" while a Telegram bot is configured) means
// the Telegram conversation of that allowed user: the reply and files are sent there. A string key (also ?chat= or
// X-Mnemo-Chat), or no Telegram bot at all, means an API conversation: the turn's events appear on GET /v1/stream and
// files wait in the outbox for GET /v1/files/{id}, exactly like a turn the client started itself.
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
		// a Telegram ID
	case json.Unmarshal(req.Chat, &key) == nil:
		chat = a.chatKey(r, key)
	default:
		apiError(w, 400, `"chat" must be a Telegram user ID or a conversation key`)
		return
	}
	telegram := a.channel() != nil && a.cfg.AllowedIDs[chat]
	if !telegram && chat > 0 && a.channel() != nil {
		apiError(w, 403, "chat is not an allowed Telegram user")
		return
	}
	if req.Label == "" {
		req.Label = "定时任务"
	}
	label := truncate(strings.ReplaceAll(req.Label, "\n", " "), triggerMaxLabel)
	slog.Info("scheduled task accepted", "label", label, "chat", chat)
	if telegram {
		a.goBG(func() { a.runScheduled(chat, label, req.Prompt) })
	} else {
		a.goBG(func() { a.runScheduledAPI(chat, label, req.Prompt) })
	}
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
	ctx, cancel := context.WithTimeout(a.bg, triggerTimeout)
	defer cancel()
	r, err := a.RespondTools(ctx, chat, "", nil, TurnOpts{Instruction: instruction, Outbox: true, Stream: true})
	if err != nil {
		slog.Warn("scheduled turn failed", "label", label, "err", err)
		a.hub.publish(chat, TurnEvent{Kind: EvError, Text: fmt.Sprintf("定时任务「%s」没有成功：%s", label, truncate(err.Error(), 200))})
		return
	}
	slog.Info("scheduled task finished", "label", label, "chars", len([]rune(r.Text)), "files", len(r.Files))
}

// runScheduled runs one scheduled turn like a normal one (persona, memory, tools, plugins) and sends the result.
func (a *App) runScheduled(chat int64, label, prompt string) {
	a.runScheduledText(chat, label, scheduledInstruction(label, prompt))
}

// runScheduledText is runScheduled with the finished instruction.
func (a *App) runScheduledText(chat int64, label, instruction string) {
	l := a.chatLock(chat)
	l.Lock()
	defer l.Unlock()
	a.touch(chat)
	defer a.touch(chat)
	defer a.emit("turn_done", chat, map[string]any{"origin": "scheduled", "replied": true}) // a failure notice or a "nothing came back" note is sent too
	ctx, cancel := context.WithTimeout(a.bg, triggerTimeout)
	defer cancel()
	a.channel().Typing(ctx, chat)
	r, err := a.RespondTools(ctx, chat, "", nil, TurnOpts{Instruction: instruction, Deliver: a.canSendFiles(), Voice: a.voiceReady()})
	if err != nil {
		slog.Warn("scheduled turn failed", "label", label, "err", err)
		a.send(ctx, chat, fmt.Sprintf("定时任务「%s」没有成功：%s", label, truncate(err.Error(), 200)))
		return
	}
	text := strings.TrimSpace(r.Text)
	if text == "" && len(r.Files) == 0 && !r.VoiceSent {
		text = fmt.Sprintf("定时任务「%s」跑完了，但模型没有给出任何内容。", label)
	}
	slog.Info("scheduled task finished", "label", label, "chars", len([]rune(text)), "files", len(r.Files))
	if text != "" {
		a.sendReply(ctx, chat, text)
	}
	a.deliverFiles(ctx, chat, r.Files)
}
