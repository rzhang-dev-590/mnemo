package engine

import (
	"time"
)

// TurnEventKind says what happened during a turn. A frontend that wants live progress (the web page, a status line in
// Telegram) subscribes with TurnOpts.OnEvent instead of waiting for the final Reply.
type TurnEventKind string

const (
	EvToolCall   TurnEventKind = "tool_call"   // the model asked for a tool; it is about to run
	EvToolResult TurnEventKind = "tool_result" // the tool finished; Text is a short preview, Elapsed how long it took
	EvFile       TurnEventKind = "file"        // a tool produced a file for the user (Name, Mime, Size)
	EvText       TurnEventKind = "text"        // the final reply text; authoritative, replaces anything shown from delta events
	EvDelta      TurnEventKind = "delta"       // live preview: the next piece of the reply being written (only when TurnOpts.Stream)
	EvReset      TurnEventKind = "reset"       // throw away the delta text shown so far; the model went on to call a tool or the text was dropped
	EvUser       TurnEventKind = "user"        // a user message was stored (so other frontends can show it)
	EvError      TurnEventKind = "error"       // the turn failed; Text says why
	EvNotice     TurnEventKind = "notice"      // something the user should see right away (a plugin notice, a file receipt)
)

// TurnEvent is one step of a turn. Events are produced by the engine from what really happened, never from what the
// model says happened, and they are not stored in the conversation history.
type TurnEvent struct {
	Seq       int64         `json:"seq"` // per conversation, assigned by the hub; use it as SSE Last-Event-ID
	Chat      int64         `json:"-"`   // set by the hub; clients address conversations by their own key
	Kind      TurnEventKind `json:"kind"`
	CallID    string        `json:"call_id,omitempty"`    // tool_call / tool_result: the model's call id
	Name      string        `json:"name,omitempty"`       // tool name, or the file name for EvFile
	Args      string        `json:"args,omitempty"`       // tool_call: the raw JSON arguments
	Text      string        `json:"text,omitempty"`       // tool_result: preview of the result; text, user, error: the content
	Mime      string        `json:"mime,omitempty"`       // file
	FileID    string        `json:"file_id,omitempty"`    // file: download it with GET /v1/files/{file_id}
	Size      int           `json:"size,omitempty"`       // file: bytes
	Voice     bool          `json:"voice,omitempty"`      // file: a spoken message (play it, do not offer it as a download)
	Spoken    bool          `json:"spoken,omitempty"`     // text: the reply was also sent as a voice file in this turn
	VoiceOnly bool          `json:"voice_only,omitempty"` // text: it was spoken and TTS_TEXT is off, so the text is only a transcript
	Elapsed   time.Duration `json:"-"`                    // tool_result
	Millis    int64         `json:"elapsed_ms,omitempty"` // Elapsed in milliseconds, filled in on emit
}

const resultPreviewRunes = 300

// emitTurn delivers an event to the turn's subscriber, if any. A slow or panicking subscriber must not break the turn,
// so callers should keep OnEvent cheap; it runs on the turn's goroutine.
func (o TurnOpts) emitTurn(e TurnEvent) {
	e.Millis = e.Elapsed.Milliseconds()
	if o.OnEvent != nil {
		o.OnEvent(e)
	}
}
