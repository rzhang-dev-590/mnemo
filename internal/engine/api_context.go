package engine

import (
	"encoding/json"
	"net/http"
	"strings"

	"mnemo/internal/textutil"
)

type ctxSection struct {
	Title   string `json:"title"`
	Tokens  int    `json:"tokens"`
	Content string `json:"content"`
}

type ctxMessage struct {
	Role     string       `json:"role"`
	Tokens   int          `json:"tokens"`
	Content  string       `json:"content,omitempty"`
	Sections []ctxSection `json:"sections,omitempty"` // the system prompt, cut at its "## " headings
}

type ctxTool struct {
	Name   string `json:"name"`
	Tokens int    `json:"tokens"`
}

// apiContext (GET /v1/context) shows what the next turn of a conversation would send to the model: the system prompt
// by section, the recent window, and the tools on offer, each with an estimated token count. query (default: the last
// thing the user said) is what the memories are searched with. It changes nothing.
func (a *App) apiContext(w http.ResponseWriter, r *http.Request) {
	chat := a.chatKey(r, "")
	query := r.URL.Query().Get("query")
	if query == "" {
		if m, ok := a.st.LastByRole(chat, "user", 1<<62); ok {
			query = m.Content
		}
	}
	msgs, _ := a.promptFor(r.Context(), chat, "（下一条用户消息）", 0, query)
	out := struct {
		Query    string       `json:"query"`
		Budget   int          `json:"recent_budget_tokens"`
		Messages []ctxMessage `json:"messages"`
		Tools    []ctxTool    `json:"tools"`
		Tokens   int          `json:"tokens"`
		ToolTok  int          `json:"tool_tokens"`
	}{Query: query, Budget: a.cfg.RecentTokens * 3 / 2, Messages: []ctxMessage{}, Tools: []ctxTool{}}
	for _, m := range msgs {
		text, _ := m.Content.(string)
		cm := ctxMessage{Role: m.Role, Tokens: textutil.EstTokens(text)}
		if m.Role == "system" {
			cm.Sections = splitSections(text)
		} else {
			cm.Content = text
		}
		out.Tokens += cm.Tokens
		out.Messages = append(out.Messages, cm)
	}
	if raw, err := a.mergeTools(nil); err == nil && len(raw) > 0 {
		var defs []json.RawMessage
		if json.Unmarshal(raw, &defs) == nil {
			for _, d := range defs {
				var v struct {
					Function struct{ Name string } `json:"function"`
				}
				json.Unmarshal(d, &v)
				t := textutil.EstTokens(string(d))
				out.Tools = append(out.Tools, ctxTool{Name: v.Function.Name, Tokens: t})
				out.ToolTok += t
			}
		}
	}
	writeJSON(w, out)
}

// splitSections cuts a system prompt at its "## " headings; what comes before the first one is the persona.
func splitSections(s string) []ctxSection {
	var out []ctxSection
	for i, part := range strings.Split(s, "\n\n## ") {
		title, body := "人设", part
		if i > 0 {
			title, body, _ = strings.Cut(part, "\n")
		}
		out = append(out, ctxSection{Title: title, Tokens: textutil.EstTokens(body), Content: strings.TrimSpace(body)})
	}
	return out
}
