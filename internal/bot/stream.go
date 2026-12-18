package bot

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
	EvText       TurnEventKind = "text"        // the final reply text (not streamed token by token yet)
)

// TurnEvent is one step of a turn. Events are produced by the engine from what really happened, never from what the
// model says happened, and they are not stored in the conversation history.
type TurnEvent struct {
	Kind    TurnEventKind
	CallID  string        // tool_call / tool_result: the model's call id
	Name    string        // tool name, or the file name for EvFile
	Args    string        // tool_call: the raw JSON arguments
	Text    string        // tool_result: preview of the result; text: the reply
	Mime    string        // file
	Size    int           // file: bytes
	Elapsed time.Duration // tool_result
}

const resultPreviewRunes = 300

// emitTurn delivers an event to the turn's subscriber, if any. A slow or panicking subscriber must not break the turn,
// so callers should keep OnEvent cheap; it runs on the turn's goroutine.
func (o TurnOpts) emitTurn(e TurnEvent) {
	if o.OnEvent != nil {
		o.OnEvent(e)
	}
}
