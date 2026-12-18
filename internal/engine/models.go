package engine

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"mnemo/internal/llm"
)

// Chat backends. The backend from LLM_* is always there as "default"; models.json adds named ones (see
// internal/config/models.go). Each conversation uses one of them, chosen with /model, PUT /v1/backends or the "model"
// field of /v1/chat/completions, and the choice is remembered. Only the conversation model switches: memory
// maintenance, vision, embeddings and speech keep their own backends, so changing the chat model never changes how
// memories are written or searched.

// Backend is one selectable chat model.
type Backend struct {
	Name  string
	Label string // for menus
	Model string // the provider's model id
	Chat  llm.Completer
}

func (b Backend) title() string {
	if b.Label != "" {
		return b.Label
	}
	return b.Name
}

func (a *App) initBackends(extra []Backend) {
	a.backends = append([]Backend{{Name: "default", Label: "default", Model: a.cfg.LLM.Model, Chat: a.chat}}, extra...)
}

func (a *App) backendByName(name string) (Backend, bool) {
	for _, b := range a.backends {
		if b.Name == name {
			if name == "default" {
				b.Chat = a.chat // the LLM_* backend is whatever the app was given (tests swap it)
			}
			return b, true
		}
	}
	return Backend{}, false
}

func modelKey(chat int64) string { return fmt.Sprintf("model:%d", chat) }

// backendFor picks the backend for a turn: the caller's override, else the conversation's saved choice, else the
// configured default. A saved name that no longer exists (models.json changed) falls back quietly.
func (a *App) backendFor(chat int64, override string) Backend {
	for _, name := range []string{override, a.st.Meta(modelKey(chat)), a.cfg.DefaultModel} {
		if name == "" {
			continue
		}
		if b, ok := a.backendByName(name); ok {
			return b
		}
	}
	b, _ := a.backendByName("default")
	return b
}

// selectBackend remembers the conversation's choice.
func (a *App) selectBackend(chat int64, name string) (Backend, error) {
	b, ok := a.backendByName(name)
	if !ok {
		return Backend{}, fmt.Errorf("没有叫 %q 的模型", name)
	}
	if err := a.st.SetMeta(modelKey(chat), b.Name); err != nil {
		return Backend{}, err
	}
	return b, nil
}

// ---------------------------------------------------------------- /model

func (a *App) modelCommand(chat int64, rest string, reply func(string)) {
	if rest != "" {
		b, err := a.selectBackend(chat, rest)
		if err != nil {
			reply(err.Error() + "。发 /model 看有哪些。")
			return
		}
		reply(fmt.Sprintf("这个对话现在用：%s（%s）。记忆整理、读图、嵌入不受影响。", b.title(), b.Model))
		return
	}
	cur := a.backendFor(chat, "").Name
	var sb strings.Builder
	sb.WriteString("可用的对话模型（/model <名字> 切换，只影响这个对话）：\n")
	for _, b := range a.backends {
		mark := "  "
		if b.Name == cur {
			mark = "▶ "
		}
		fmt.Fprintf(&sb, "%s%s — %s\n", mark, b.Name, b.Model)
	}
	reply(strings.TrimRight(sb.String(), "\n"))
}

// ---------------------------------------------------------------- client API
//
//	GET /v1/backends?chat=<key>   {"data":[{"name","label","model","current"}]}  (URLs and keys are never listed)
//	PUT /v1/backends?chat=<key>   {"name":"gemini"}  choose the conversation's model; 404 if there is no such backend

func (a *App) apiBackends(w http.ResponseWriter, r *http.Request) {
	chat := a.chatKey(r, "")
	cur := a.backendFor(chat, "").Name
	list := make([]map[string]any, 0, len(a.backends))
	for _, b := range a.backends {
		list = append(list, map[string]any{"name": b.Name, "label": b.title(), "model": b.Model, "current": b.Name == cur})
	}
	writeJSON(w, map[string]any{"data": list})
}

func (a *App) apiSetBackend(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
		Chat string `json:"chat"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil || req.Name == "" {
		apiError(w, 400, `body must be {"name": "<backend name>"}`)
		return
	}
	chat := a.chatKey(r, req.Chat)
	b, err := a.selectBackend(chat, req.Name)
	if err != nil {
		apiError(w, 404, err.Error())
		return
	}
	writeJSON(w, map[string]any{"name": b.Name, "label": b.title(), "model": b.Model, "current": true})
}

// chatModelHook lets the OpenAI-compatible endpoint pick a backend by its "model" field.
func (a *App) overrideFor(model string) string {
	if model == a.cfg.APIModel || model == "" {
		return ""
	}
	if _, ok := a.backendByName(model); ok {
		return model
	}
	return ""
}
