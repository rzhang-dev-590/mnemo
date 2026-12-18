package engine

import (
	"log/slog"
	"strings"
	"time"
)

// turnTrace follows one turn's tool use so the engine can write it to the tool log (toolcalls.jsonl) and say how the
// turn ended. It is created for every turn but stays empty, and writes nothing, unless a tool actually runs.
type turnTrace struct {
	base    int64 // id of the message the turn follows: the user message, or the last message for a scheduled turn
	turn    int64 // serial in the tool log; 0 until the first tool runs
	seq     int
	limited bool // the tool-round cap was reached and the model was told to wrap up
	handoff bool // the turn went back to an API client to run its own tools; it continues in the next request
}

// recordCall writes one executed tool call, with its full arguments and result, to the tool log.
func (a *App) recordCall(chat int64, tr *turnTrace, c toolCall, out string, took time.Duration) {
	if tr.turn == 0 {
		tr.turn = a.st.BeginTurn()
	}
	tr.seq++
	if err := a.st.AddToolCall(chat, tr.turn, tr.base, tr.seq, c.Function.Name, c.ID, c.Function.Arguments, out, !toolFailed(out), took.Milliseconds()); err != nil {
		slog.Warn("cannot write the tool log", "err", err)
	}
}

// finishTrace records how a turn that used tools ended. Turns without tool calls leave no trace.
func (a *App) finishTrace(chat int64, tr *turnTrace, err error) {
	if tr.turn == 0 || tr.handoff {
		return
	}
	status, note := "done", ""
	switch {
	case err != nil:
		status, note = "error", truncate(err.Error(), 160)
	case tr.limited:
		status = "limit"
	}
	if e := a.st.EndTurn(chat, tr.turn, tr.base, status, note); e != nil {
		slog.Warn("cannot write the tool log", "err", e)
	}
}

// lastMsgID is the id of the newest stored message of a chat (0 when there is none).
func (a *App) lastMsgID(chat int64) int64 {
	var id int64
	for _, role := range []string{"user", "assistant"} {
		if m, ok := a.st.LastByRole(chat, role, 0); ok && m.ID > id {
			id = m.ID
		}
	}
	return id
}

// failurePrefixes are the openings of every failure text the tools return (plugin calls, built-ins, send_voice). Tool
// outputs are plain text for the model, so this is how the engine tells a failed call from a finished one.
var failurePrefixes = []string{
	"插件调用失败", taskFailPrefix, "参数不是合法", "当前渠道不能发送语音", "text 不能为空", "语音没发出去",
	"query 不能为空", "搜索失败", "url 必须", "抓取失败", "未能获取到可用内容", "未知工具：",
}

func toolFailed(out string) bool {
	out = strings.TrimSpace(out)
	for _, p := range failurePrefixes {
		if strings.HasPrefix(out, p) {
			return true
		}
	}
	return false
}
