package store

import (
	"encoding/json"
	"strings"
)

// toolcalls.jsonl is the append-only record of what the engine actually ran: one "call" line per tool call with its
// full arguments and result, and one "turn" line when a turn that used tools ends. It is never sent to the model
// wholesale; the prompt only gets the short progress summary built by ToolProgress. Each entry says which message
// it follows, so a summary of the conversation (or /reset) retires the matching progress automatically.

// ToolEntry is one line of toolcalls.jsonl.
type ToolEntry struct {
	Kind   string  `json:"kind"` // "call" or "turn"
	Turn   int64   `json:"turn"` // serial number of the turn the entry belongs to
	Chat   int64   `json:"chat"`
	After  int64   `json:"after"` // id of the last message when the turn's first tool ran
	Seq    int     `json:"seq,omitempty"`
	Name   string  `json:"name,omitempty"`
	CallID string  `json:"call_id,omitempty"`
	Args   string  `json:"args,omitempty"`
	Result string  `json:"result,omitempty"`
	Cut    bool    `json:"cut,omitempty"` // Result was truncated to MaxToolResult bytes
	OK     bool    `json:"ok,omitempty"`
	Ms     int64   `json:"ms,omitempty"`
	Status string  `json:"status,omitempty"` // turn: done, limit, error
	Note   string  `json:"note,omitempty"`   // turn: why, for error
	TS     float64 `json:"ts"`
}

// MaxToolResult bounds what one result may add to the log.
const MaxToolResult = 256 << 10

// CallBrief is the light, in-memory form of a call (no arguments, no full result).
type CallBrief struct {
	Name    string
	OK      bool
	Ms      int64
	Preview string // first line of the result, short
}

// TurnBrief is one turn's tool activity as the prompt sees it.
type TurnBrief struct {
	Turn   int64
	After  int64
	Calls  []CallBrief
	Status string // "" while the turn has no end line (still running, or the process died)
	Note   string
}

const (
	maxBriefTurns = 40 // per chat, in memory
	previewRunes  = 120
)

// BeginTurn reserves the serial number of a turn that is about to use tools.
func (s *Store) BeginTurn() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.nextTurn
	s.nextTurn++
	return n
}

// AddToolCall records one executed tool call.
func (s *Store) AddToolCall(chat, turn, after int64, seq int, name, callID, args, result string, ok bool, ms int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeOnly(); err != nil {
		return err
	}
	e := ToolEntry{Kind: "call", Turn: turn, Chat: chat, After: after, Seq: seq, Name: name, CallID: callID, Args: args, Result: result, OK: ok, Ms: ms, TS: Now()}
	if len(e.Result) > MaxToolResult {
		e.Result, e.Cut = strings.ToValidUTF8(e.Result[:MaxToolResult], ""), true
	}
	if err := appendJSON(s.toolFile, e); err != nil {
		return err
	}
	s.indexTool(e)
	return nil
}

// EndTurn records how a turn that used tools ended.
func (s *Store) EndTurn(chat, turn, after int64, status, note string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeOnly(); err != nil {
		return err
	}
	e := ToolEntry{Kind: "turn", Turn: turn, Chat: chat, After: after, Status: status, Note: note, TS: Now()}
	if err := appendJSON(s.toolFile, e); err != nil {
		return err
	}
	s.indexTool(e)
	return nil
}

func (s *Store) indexTool(e ToolEntry) {
	if e.Turn >= s.nextTurn {
		s.nextTurn = e.Turn + 1
	}
	list := s.tools[e.Chat]
	var t *TurnBrief
	for i := len(list) - 1; i >= 0 && i >= len(list)-3; i-- {
		if list[i].Turn == e.Turn {
			t = &list[i]
			break
		}
	}
	if t == nil {
		list = append(list, TurnBrief{Turn: e.Turn, After: e.After})
		t = &list[len(list)-1]
	}
	switch e.Kind {
	case "call":
		t.Calls = append(t.Calls, CallBrief{Name: e.Name, OK: e.OK, Ms: e.Ms, Preview: preview(e.Result)})
	case "turn":
		t.Status, t.Note = e.Status, e.Note
	}
	if len(list) > maxBriefTurns {
		list = append([]TurnBrief(nil), list[len(list)-maxBriefTurns:]...)
	}
	s.tools[e.Chat] = list
}

func preview(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > previewRunes {
		return string(r[:previewRunes]) + "…"
	}
	return s
}

// ToolProgress returns the most recent turns (oldest first, at most n) that used tools since the conversation was last
// summarised or reset: the part of the history the model should still know it did.
func (s *Store) ToolProgress(chat int64, n int) []TurnBrief {
	s.mu.Lock()
	defer s.mu.Unlock()
	cut := s.st.SummarizedUpTo[chat]
	var out []TurnBrief
	for _, t := range s.tools[chat] {
		if t.After > cut {
			c := t
			c.Calls = append([]CallBrief(nil), t.Calls...)
			out = append(out, c)
		}
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

// ToolLog returns the full entries of one chat's tool log, oldest first (for export and inspection).
func (s *Store) ToolLog(chat int64) ([]ToolEntry, error) {
	var out []ToolEntry
	err := readLines(s.path("toolcalls.jsonl"), func(b []byte) error {
		var e ToolEntry
		if err := json.Unmarshal(b, &e); err != nil {
			return nil // a damaged line is skipped like in the other logs
		}
		if e.Chat == chat {
			out = append(out, e)
		}
		return nil
	})
	return out, err
}
