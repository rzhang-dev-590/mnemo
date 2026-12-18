package tgbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"mnemo/internal/client"
	"mnemo/internal/telegram"
)

// ---- a fake mnemo server

type fakeMnemo struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	messages []string // "chat:text"
	uploads  []string // "chat:name:mime:caption"
	commands []string
	afters   []string
	events   chan string // raw SSE "data:" payloads; the stream handler writes them
	dropNext chan bool   // true: end the current stream connection
}

func newFakeMnemo(t *testing.T) *fakeMnemo {
	f := &fakeMnemo{t: t, events: make(chan string, 32), dropNext: make(chan bool, 4)}
	mux := http.NewServeMux()
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer k" {
				http.Error(w, `{"error":{"message":"bad key"}}`, 401)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("POST /v1/messages", auth(func(w http.ResponseWriter, r *http.Request) {
		var b struct{ Text string }
		json.NewDecoder(r.Body).Decode(&b)
		f.mu.Lock()
		f.messages = append(f.messages, r.URL.Query().Get("chat")+":"+b.Text)
		f.mu.Unlock()
		w.WriteHeader(202)
		io.WriteString(w, `{"status":"accepted"}`)
	}))
	mux.HandleFunc("POST /v1/command", auth(func(w http.ResponseWriter, r *http.Request) {
		var b struct{ Text string }
		json.NewDecoder(r.Body).Decode(&b)
		f.mu.Lock()
		f.commands = append(f.commands, r.URL.Query().Get("chat")+":"+b.Text)
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]string{"text": "ran " + b.Text})
	}))
	mux.HandleFunc("POST /v1/files", auth(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
		}
		file, hdr, _ := r.FormFile("file")
		data, _ := io.ReadAll(file)
		f.mu.Lock()
		f.uploads = append(f.uploads, fmt.Sprintf("%s:%s:%s:%s:%s", r.URL.Query().Get("chat"), hdr.Filename, hdr.Header.Get("Content-Type"), r.FormValue("text"), data))
		f.mu.Unlock()
		if strings.HasPrefix(hdr.Header.Get("Content-Type"), "image/") && string(data) == "VISIONOFF" {
			w.WriteHeader(409)
			io.WriteString(w, `{"error":{"message":"当前没有启用读图后端"}}`)
			return
		}
		w.WriteHeader(202)
		if strings.HasPrefix(hdr.Header.Get("Content-Type"), "audio/") {
			io.WriteString(w, `{"status":"accepted","heard":"帮我讲讲特征值"}`)
			return
		}
		io.WriteString(w, `{"status":"accepted"}`)
	}))
	mux.HandleFunc("GET /v1/files/{id}", auth(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "BYTES-"+r.PathValue("id"))
	}))
	mux.HandleFunc("GET /v1/commands", auth(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[{"command":"help","description":"帮助"}]}`)
	}))
	mux.HandleFunc("GET /v1/stream", auth(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.afters = append(f.afters, r.URL.Query().Get("chat")+":"+r.URL.Query().Get("after"))
		f.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		fmt.Fprint(w, ": ok\n\n")
		fl.Flush()
		for {
			select {
			case <-r.Context().Done():
				return
			case ev := <-f.events:
				fmt.Fprintf(w, "event: x\ndata: %s\n\n", ev)
				fl.Flush()
			case <-f.dropNext:
				return
			}
		}
	}))
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeMnemo) emit(e client.Event) { b, _ := json.Marshal(e); f.events <- string(b) }

// ---- a fake Telegram bot

type fakeBot struct {
	mu      sync.Mutex
	updates chan telegram.Update
	sent    []string // "kind:chat:text"
	cmds    []telegram.BotCommand
	files   map[string][]byte
}

func newFakeBot() *fakeBot {
	return &fakeBot{updates: make(chan telegram.Update, 16), files: map[string][]byte{}}
}

func (b *fakeBot) rec(s string) { b.mu.Lock(); b.sent = append(b.sent, s); b.mu.Unlock() }
func (b *fakeBot) log() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.sent...)
}

func (b *fakeBot) Updates(ctx context.Context, offset int64, _ int) ([]telegram.Update, error) {
	select {
	case u := <-b.updates:
		return []telegram.Update{u}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(50 * time.Millisecond):
		return nil, nil
	}
}
func (b *fakeBot) Send(_ context.Context, c int64, t string) error {
	b.rec(fmt.Sprintf("text:%d:%s", c, t))
	return nil
}
func (b *fakeBot) SendRich(_ context.Context, c int64, t string) error {
	b.rec(fmt.Sprintf("rich:%d:%s", c, t))
	return nil
}
func (b *fakeBot) SendFile(_ context.Context, c int64, n, m string, d []byte) error {
	b.rec(fmt.Sprintf("file:%d:%s:%s:%s", c, n, m, d))
	return nil
}
func (b *fakeBot) SendVoice(_ context.Context, c int64, n string, d []byte) error {
	b.rec(fmt.Sprintf("voice:%d:%s:%s", c, n, d))
	return nil
}
func (b *fakeBot) SetCommands(_ context.Context, _ int64, c []telegram.BotCommand) error {
	b.mu.Lock()
	b.cmds = c
	b.mu.Unlock()
	return nil
}
func (b *fakeBot) Typing(context.Context, int64) {}
func (b *fakeBot) Download(_ context.Context, id string) ([]byte, error) {
	if d, ok := b.files[id]; ok {
		return d, nil
	}
	return nil, fmt.Errorf("no file %s", id)
}

func upd(from int64, m telegram.Message) telegram.Update {
	m.Chat = telegram.Chat{ID: from, Type: "private"}
	m.From = &telegram.User{ID: from}
	return telegram.Update{UpdateID: 1, Message: &m}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func start(t *testing.T, f *fakeMnemo, bot *fakeBot, allowed ...int64) {
	t.Helper()
	al := map[int64]bool{}
	for _, id := range allowed {
		al[id] = true
	}
	b := New(bot, &client.Client{Base: f.srv.URL, Key: "k"}, Config{Allowed: al, Rich: true, OffsetFile: t.TempDir() + "/off"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { b.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

// ---- tests

func TestWhatTheUserSendsReachesMnemoWithTheChatID(t *testing.T) {
	f, bot := newFakeMnemo(t), newFakeBot()
	bot.files["p1"], bot.files["v1"], bot.files["d1"] = []byte("JPEG"), []byte("OGG"), []byte("ZIP")
	start(t, f, bot, 42)

	bot.updates <- upd(42, telegram.Message{Text: "你好"})
	bot.updates <- upd(42, telegram.Message{Text: "/status"})
	bot.updates <- upd(42, telegram.Message{Caption: "看这个", Photo: []telegram.PhotoSize{{FileID: "p1"}}})
	bot.updates <- upd(42, telegram.Message{Document: &telegram.Document{FileID: "d1", FileName: "a.zip", MimeType: "application/zip"}})
	bot.updates <- upd(42, telegram.Message{Voice: &telegram.Voice{FileID: "v1", MimeType: "audio/ogg"}})
	bot.updates <- upd(7, telegram.Message{Text: "我是陌生人"})
	bot.updates <- upd(42, telegram.Message{Text: "最后一句"})

	waitFor(t, "last message", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.messages) == 2 })
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.messages[0] != "42:你好" || f.messages[1] != "42:最后一句" {
		t.Fatalf("messages %v (a stranger's text must never arrive)", f.messages)
	}
	if len(f.commands) != 1 || f.commands[0] != "42:/status" {
		t.Fatalf("commands %v", f.commands)
	}
	want := []string{"42:photo.jpg:image/jpeg:看这个:JPEG", "42:a.zip:application/zip::ZIP", "42:voice.ogg:audio/ogg::OGG"}
	for i, w := range want {
		if i >= len(f.uploads) || f.uploads[i] != w {
			t.Fatalf("uploads %q, want %q", f.uploads, want)
		}
	}
	waitFor(t, "echoes", func() bool {
		return contains(bot.log(), "text:42:🎤 帮我讲讲特征值") && contains(bot.log(), "text:42:ran /status")
	})
}

func TestServerRefusalsAreShownToTheUser(t *testing.T) {
	f, bot := newFakeMnemo(t), newFakeBot()
	bot.files["p1"] = []byte("VISIONOFF")
	start(t, f, bot, 42)
	bot.updates <- upd(42, telegram.Message{Photo: []telegram.PhotoSize{{FileID: "p1"}}})
	waitFor(t, "refusal", func() bool { return contains(bot.log(), "text:42:当前没有启用读图后端") })
}

func TestEventsBecomeTelegramMessages(t *testing.T) {
	f, bot := newFakeMnemo(t), newFakeBot()
	start(t, f, bot, 42)
	waitFor(t, "stream open", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.afters) == 1 })

	f.emit(client.Event{Seq: 1, Kind: "user", Text: "hi"})
	f.emit(client.Event{Seq: 2, Kind: "tool_call", Name: "x"})
	f.emit(client.Event{Seq: 3, Kind: "delta", Text: "partial"})
	f.emit(client.Event{Seq: 4, Kind: "file", Name: "reply.mp3", Mime: "audio/mpeg", FileID: "v9", Voice: true})
	f.emit(client.Event{Seq: 5, Kind: "text", Text: "转写文字", Spoken: true, VoiceOnly: true})
	f.emit(client.Event{Seq: 6, Kind: "file", Name: "r.txt", Mime: "text/plain", FileID: "f9"})
	f.emit(client.Event{Seq: 7, Kind: "notice", Text: "📥 saved"})
	f.emit(client.Event{Seq: 8, Kind: "text", Text: "最终回复"})
	f.emit(client.Event{Seq: 9, Kind: "error", Text: "boom"})

	waitFor(t, "all output", func() bool { return len(bot.log()) >= 5 })
	got := bot.log()
	want := []string{"voice:42:reply.mp3:BYTES-v9", "file:42:r.txt:text/plain:BYTES-f9", "text:42:📥 saved", "rich:42:最终回复", "text:42:出错了：boom"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got  %q\nwant %q (deltas, tool calls and a voice-only transcript are not sent)", got, want)
	}
}

func TestStreamResumesFromTheLastEventAndSurvivesAServerRestart(t *testing.T) {
	f, bot := newFakeMnemo(t), newFakeBot()
	start(t, f, bot, 42)
	waitFor(t, "first connection", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.afters) == 1 })
	f.emit(client.Event{Seq: 57, Kind: "text", Text: "一"})
	waitFor(t, "first text", func() bool { return len(bot.log()) == 1 })
	f.dropNext <- true
	waitFor(t, "reconnect", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.afters) == 2 })
	f.mu.Lock()
	first, second := f.afters[0], f.afters[1]
	f.mu.Unlock()
	if first != fmt.Sprintf("42:%d", client.MaxAfter) || second != "42:57" {
		t.Fatalf("after values %q then %q", first, second)
	}
	// a restarted server numbers events from 1 again; they must not be dropped for being "older"
	f.emit(client.Event{Seq: 1, Kind: "text", Text: "二"})
	waitFor(t, "text after restart", func() bool { return contains(bot.log(), "rich:42:二") })
}

func TestCommandMenuIsPublishedFromTheServer(t *testing.T) {
	f, bot := newFakeMnemo(t), newFakeBot()
	start(t, f, bot, 42)
	waitFor(t, "menu", func() bool {
		bot.mu.Lock()
		defer bot.mu.Unlock()
		return len(bot.cmds) == 1 && bot.cmds[0].Command == "help"
	})
}

func TestWithoutAnAllowListTheUserIsToldTheirID(t *testing.T) {
	f, bot := newFakeMnemo(t), newFakeBot()
	start(t, f, bot)
	bot.updates <- upd(99, telegram.Message{Text: "hi"})
	waitFor(t, "id notice", func() bool {
		for _, s := range bot.log() {
			if strings.HasPrefix(s, "text:99:") && strings.Contains(s, "99") {
				return true
			}
		}
		return false
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.messages) != 0 {
		t.Fatal("nothing may be forwarded without an allow list")
	}
}
