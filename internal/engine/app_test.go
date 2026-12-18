package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"mnemo/internal/config"
	"mnemo/internal/store"
	"mnemo/internal/telegram"
	"mnemo/internal/testutil"
)

func newApp(t *testing.T, allowed string) (*App, *fakeTG, *testutil.Chat, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	cfg, _ := config.Load(func(k string) string {
		return map[string]string{"DATA_DIR": dir, "ALLOWED_USER_IDS": allowed, "EXTRACT_EVERY": "1", "LLM_MODEL": "chat-m"}[k]
	})
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	tg := &fakeTG{}
	chat := &testutil.Chat{Replies: []string{"早呀，今天想学什么？"}}
	maint := &testutil.Chat{Replies: []string{`{"memories":[{"kind":"fact","text":"用户周五要交线代作业","importance":4}],"learning":[]}`}}
	app, err := newBound(cfg, Deps{Store: st, Chat: chat, Maint: maint, Embed: &testutil.Embed{Name: "e"}, Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	tg.bind(app)
	return app, tg, chat, st
}

func msg(uid int64, text string) telegram.Update {
	return telegram.Update{UpdateID: 1, Message: &telegram.Message{Chat: telegram.Chat{ID: uid, Type: "private"}, From: &telegram.User{ID: uid}, Text: text}}
}

func TestTurnExtractsMemoryAndCommandsWork(t *testing.T) {
	app, tg, chat, st := newApp(t, "42")
	ctx := context.Background()
	app.Handle(ctx, msg(42, "我周五要交线代作业"))
	app.Wait()
	if tg.sent[0] != "早呀，今天想学什么？" || len(chat.Calls) != 1 {
		t.Fatalf("reply not sent: %v", tg.sent)
	}
	if len(st.ActiveMemories()) != 1 {
		t.Fatal("background extraction did not store a memory")
	}
	app.Handle(ctx, msg(42, "/memory 线代"))
	if !strings.Contains(tg.last(), "线代作业") {
		t.Fatalf("/memory: %q", tg.last())
	}
	app.Handle(ctx, msg(42, "/pin"))
	app.Handle(ctx, msg(42, "/pins"))
	if !strings.Contains(tg.last(), "早呀") {
		t.Fatalf("/pins: %q", tg.last())
	}
	id := st.ActiveMemories()[0].ID
	app.Handle(ctx, msg(42, "/edit "+itoa(id)+" 用户周六要交作业"))
	app.Handle(ctx, msg(42, "/forget "+itoa(id)))
	if len(st.ActiveMemories()) != 0 {
		t.Fatal("/forget failed")
	}
	app.Handle(ctx, msg(42, "/status"))
	if !strings.Contains(tg.last(), "chat-m") {
		t.Fatalf("/status: %q", tg.last())
	}
	// the next turn's prompt must not contain the deleted memory
	app.Handle(ctx, msg(42, "继续"))
	app.Wait()
	last := chat.Calls[len(chat.Calls)-1]
	if strings.Contains(strings.Join(func() []string {
		var s []string
		for _, m := range last {
			if x, ok := m.Content.(string); ok {
				s = append(s, x)
			}
		}
		return s
	}(), "\n"), "周六要交作业") {
		t.Fatal("deleted memory leaked into prompt")
	}
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}
