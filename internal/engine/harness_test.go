package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"testing"

	"mnemo/internal/config"

	"mnemo/internal/telegram"
)

// fakeTG is a recording client of the engine's own API: it sees what a frontend would see, as events from the hub, and
// it can feed messages through the same handlers the HTTP API uses. (The Telegram frontend itself is a separate
// program, tested in internal/tgbridge; these tests only borrow its message shape, telegram.Update.)
type fakeTG struct {
	mu     sync.Mutex
	sent   []string  // text the user would be shown: replies (not voice-only transcripts), notices, errors
	voices []string  // "name:data" of each spoken message
	files  []OutFile // files produced for the user
	chats  []int64   // the conversation of each entry of files
	app    *App
}

func (f *fakeTG) record(e TurnEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch e.Kind {
	case EvText:
		if !e.VoiceOnly {
			f.sent = append(f.sent, e.Text)
		}
	case EvNotice:
		f.sent = append(f.sent, e.Text)
	case EvError:
		f.sent = append(f.sent, "出错了："+e.Text)
	case EvFile:
		of, _ := f.app.out.get(e.FileID)
		if e.Voice {
			f.voices = append(f.voices, e.Name+":"+string(of.Data))
		} else {
			f.files = append(f.files, of)
			f.chats = append(f.chats, e.Chat)
		}
	}
}

func (f *fakeTG) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sent) == 0 {
		return ""
	}
	return f.sent[len(f.sent)-1]
}

// bind makes f the recorder of app's events.
func (f *fakeTG) bind(app *App) {
	f.app = app
	app.hub.tap = f.record
	recorders.Store(app, f)
}

var recorders sync.Map // *App -> *fakeTG

func recOf(app *App) *fakeTG {
	v, _ := recorders.Load(app)
	return v.(*fakeTG)
}

func newBound(cfg *config.Config, d Deps) (*App, error) {
	app, err := New(cfg, d)
	if err != nil {
		return nil, err
	}
	(&fakeTG{}).bind(app)
	return app, nil
}

// Handle feeds one Telegram-shaped message through the API handlers and waits for the turn to finish.
func (a *App) Handle(ctx context.Context, u telegram.Update) {
	m := u.Message
	if m == nil {
		return
	}
	chat := strconv.FormatInt(m.Chat.ID, 10)
	text := m.Text
	if text == "" {
		text = m.Caption
	}
	do := func(h http.HandlerFunc, r *http.Request) {
		r = r.WithContext(ctx)
		h(httptest.NewRecorder(), r)
		a.Wait()
	}
	switch {
	case m.Voice != nil || m.Document != nil || len(m.Photo) > 0:
		name, mt := "voice.ogg", "audio/ogg"
		if m.Voice != nil && m.Voice.MimeType != "" {
			mt = m.Voice.MimeType
		}
		if m.Document != nil {
			name, mt = m.Document.FileName, m.Document.MimeType
		}
		if len(m.Photo) > 0 {
			name, mt = "photo.jpg", "image/jpeg"
		}
		var body bytes.Buffer
		w := multipart.NewWriter(&body)
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", `form-data; name="file"; filename="`+name+`"`)
		h.Set("Content-Type", mt)
		fw, _ := w.CreatePart(h)
		fw.Write([]byte("img")) // what the old fake download returned
		w.WriteField("text", text)
		w.WriteField("chat", chat)
		w.Close()
		r := httptest.NewRequest("POST", "/v1/files", &body)
		r.Header.Set("Content-Type", w.FormDataContentType())
		rec := httptest.NewRecorder()
		a.apiFileUpload(rec, r.WithContext(ctx))
		var up struct {
			Heard string `json:"heard"`
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		json.Unmarshal(rec.Body.Bytes(), &up)
		f := recOf(a)
		f.mu.Lock()
		if up.Heard != "" {
			f.sent = append(f.sent, "🎤 "+up.Heard)
		}
		if up.Error.Message != "" {
			f.sent = append(f.sent, up.Error.Message)
		}
		f.mu.Unlock()
		a.Wait()
	case strings.HasPrefix(strings.TrimSpace(text), "/"):
		r := httptest.NewRequest("POST", "/v1/command", strings.NewReader(`{"text":`+strconv.Quote(text)+`,"chat":"`+chat+`"}`)).WithContext(ctx)
		rec := httptest.NewRecorder()
		a.apiCommand(rec, r)
		var out struct {
			Text string `json:"text"`
		}
		json.Unmarshal(rec.Body.Bytes(), &out)
		if out.Text != "" {
			f := recOf(a)
			f.mu.Lock()
			f.sent = append(f.sent, out.Text)
			f.mu.Unlock()
		}
	default:
		r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"text":`+strconv.Quote(text)+`,"chat":"`+chat+`"}`))
		do(a.apiMessage, r)
	}
}

var _ = testing.Short
