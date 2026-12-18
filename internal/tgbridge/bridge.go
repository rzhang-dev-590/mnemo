// Package tgbridge is a Telegram frontend that lives outside the engine: it long-polls the Bot API, forwards what the
// user sends to a mnemo server through internal/client, and turns the server's event stream back into Telegram
// messages. It knows nothing about memory, models or tools, and mnemo knows nothing about Telegram.
package tgbridge

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"mnemo/internal/client"
	"mnemo/internal/telegram"
)

// Bot is the part of the Telegram client the bridge uses (*telegram.Client implements it).
type Bot interface {
	Updates(ctx context.Context, offset int64, timeoutSec int) ([]telegram.Update, error)
	Send(ctx context.Context, chat int64, text string) error
	SendRich(ctx context.Context, chat int64, text string) error
	SendFile(ctx context.Context, chat int64, name, mime string, data []byte) error
	SendVoice(ctx context.Context, chat int64, name string, data []byte) error
	SetCommands(ctx context.Context, chat int64, cmds []telegram.BotCommand) error
	Typing(ctx context.Context, chat int64)
	Download(ctx context.Context, fileID string) ([]byte, error)
}

type Config struct {
	Allowed    map[int64]bool // Telegram user IDs; a private chat's ID is its user's ID, and is the conversation key on the server
	Rich       bool           // send replies as Telegram rich messages (tables, LaTeX)
	OffsetFile string         // where the polling offset is kept; empty keeps it in memory only
}

type Bridge struct {
	bot Bot
	api *client.Client
	cfg Config

	mu     sync.Mutex
	typing map[int64]context.CancelFunc
	wg     sync.WaitGroup
}

func New(bot Bot, api *client.Client, cfg Config) *Bridge {
	return &Bridge{bot: bot, api: api, cfg: cfg, typing: map[int64]context.CancelFunc{}}
}

// Run follows the server's stream for every allowed chat and polls Telegram until ctx ends.
func (b *Bridge) Run(ctx context.Context) error {
	slog.Info("telegram bridge started", "allowed_users", len(b.cfg.Allowed))
	for id := range b.cfg.Allowed {
		id := id
		b.wg.Add(1)
		go func() { defer b.wg.Done(); b.follow(ctx, id) }()
	}
	b.wg.Add(1)
	go func() { defer b.wg.Done(); b.registerCommands(ctx) }()
	b.poll(ctx)
	b.wg.Wait()
	return nil
}

// ---------------------------------------------------------------- Telegram -> mnemo

func (b *Bridge) poll(ctx context.Context) {
	offset := b.loadOffset()
	for ctx.Err() == nil {
		ups, err := b.bot.Updates(ctx, offset, 50)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Warn("polling error", "err", err)
			sleep(ctx, 5*time.Second)
			continue
		}
		for _, u := range ups {
			offset = max(offset, u.UpdateID+1)
			b.handle(ctx, u)
		}
		if len(ups) > 0 {
			b.saveOffset(offset)
		}
	}
}

func (b *Bridge) loadOffset() int64 {
	if b.cfg.OffsetFile == "" {
		return 0
	}
	raw, err := os.ReadFile(b.cfg.OffsetFile)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	return n
}

func (b *Bridge) saveOffset(n int64) {
	if b.cfg.OffsetFile == "" {
		return
	}
	if err := os.WriteFile(b.cfg.OffsetFile, []byte(strconv.FormatInt(n, 10)), 0o600); err != nil {
		slog.Warn("saving the polling offset failed", "err", err)
	}
}

// handle forwards one update. Messages are posted in the order they arrive; commands run on their own goroutine
// because some of them take minutes.
func (b *Bridge) handle(ctx context.Context, u telegram.Update) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("panic while handling an update", "panic", r)
		}
	}()
	m := u.Message
	if m == nil || m.Chat.Type != "private" {
		return
	}
	chat := m.Chat.ID
	var uid int64
	if m.From != nil {
		uid = m.From.ID
	}
	if len(b.cfg.Allowed) == 0 {
		b.say(ctx, chat, fmt.Sprintf("尚未配置白名单。你的用户 ID 是 %d，请把它写入 ALLOWED_USER_IDS 后重启。", uid))
		return
	}
	if !b.cfg.Allowed[uid] {
		return
	}
	text := strings.TrimSpace(m.Text)
	if text == "" {
		text = strings.TrimSpace(m.Caption)
	}

	var (
		fileID, name, mime string
		isVoice            bool
	)
	switch {
	case len(m.Photo) > 0:
		fileID, name, mime = m.Photo[len(m.Photo)-1].FileID, "photo.jpg", "image/jpeg"
	case m.Voice != nil:
		fileID, name, mime, isVoice = m.Voice.FileID, "voice"+extFor(m.Voice.MimeType), orDefault(m.Voice.MimeType, "audio/ogg"), true
	case m.Audio != nil && strings.HasPrefix(m.Audio.MimeType, "audio/"):
		fileID, name, mime, isVoice = m.Audio.FileID, "voice"+extFor(m.Audio.MimeType), m.Audio.MimeType, true
	case m.Document != nil:
		fileID, name, mime = m.Document.FileID, orDefault(m.Document.FileName, "file"), orDefault(m.Document.MimeType, "application/octet-stream")
	}

	switch {
	case fileID != "":
		b.bot.Typing(ctx, chat)
		data, err := b.bot.Download(ctx, fileID)
		if err != nil {
			b.say(ctx, chat, "下载文件失败："+short(err.Error()))
			return
		}
		heard, err := b.api.Upload(ctx, chat, name, mime, data, text)
		if err != nil {
			b.say(ctx, chat, err.Error())
			return
		}
		if isVoice && heard != "" {
			b.say(ctx, chat, "🎤 "+heard) // what was heard, so a misheard word is visible
		}
	case strings.HasPrefix(text, "/"):
		go func() {
			out, err := b.api.Command(ctx, chat, text)
			if err != nil {
				out = err.Error()
			}
			b.say(ctx, chat, out)
		}()
	case text != "":
		if err := b.api.Message(ctx, chat, text); err != nil {
			b.say(ctx, chat, err.Error())
		}
	}
}

func extFor(mime string) string {
	switch strings.ToLower(mime) {
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "audio/mp4", "audio/x-m4a", "audio/m4a", "audio/aac":
		return ".m4a"
	case "audio/wav", "audio/x-wav", "audio/wave":
		return ".wav"
	case "audio/flac":
		return ".flac"
	}
	return ".ogg" // Telegram voice notes are OGG/Opus
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func short(s string) string {
	if r := []rune(s); len(r) > 200 {
		return string(r[:200]) + "…"
	}
	return s
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func (b *Bridge) say(ctx context.Context, chat int64, text string) {
	if text == "" {
		return
	}
	if err := b.bot.Send(ctx, chat, text); err != nil {
		slog.Warn("send failed", "err", err)
	}
}

// registerCommands publishes the server's command list as the Telegram menu, retrying while mnemo is not up yet.
func (b *Bridge) registerCommands(ctx context.Context) {
	for ctx.Err() == nil {
		list, err := b.api.Commands(ctx)
		if err == nil {
			cmds := make([]telegram.BotCommand, len(list))
			for i, c := range list {
				cmds[i] = telegram.BotCommand{Command: c.Command, Description: c.Description}
			}
			for id := range b.cfg.Allowed {
				if err := b.bot.SetCommands(ctx, id, cmds); err != nil {
					slog.Warn("cannot publish the command menu", "chat", id, "err", err)
				}
			}
			return
		}
		slog.Warn("cannot read the command list yet", "err", err)
		sleep(ctx, 10*time.Second)
	}
}

// ---------------------------------------------------------------- mnemo -> Telegram

// follow delivers one conversation's events to Telegram for as long as ctx lives.
func (b *Bridge) follow(ctx context.Context, chat int64) {
	b.api.Follow(ctx, chat, func(e client.Event) { b.deliver(ctx, chat, e) })
}

// deliver turns one event into Telegram output.
func (b *Bridge) deliver(ctx context.Context, chat int64, e client.Event) {
	switch e.Kind {
	case "user":
		b.startTyping(ctx, chat)
	case "text":
		b.stopTyping(chat)
		if e.Text == "" || e.VoiceOnly { // voice_only: the voice message already carried it
			return
		}
		var err error
		if b.cfg.Rich {
			err = b.bot.SendRich(ctx, chat, e.Text)
		} else {
			err = b.bot.Send(ctx, chat, e.Text)
		}
		if err != nil {
			slog.Warn("send failed", "err", err)
		}
	case "notice":
		b.say(ctx, chat, e.Text)
	case "error":
		b.stopTyping(chat)
		b.say(ctx, chat, "出错了："+e.Text)
	case "file":
		data, err := b.api.File(ctx, e.FileID)
		if err == nil {
			if e.Voice {
				err = b.bot.SendVoice(ctx, chat, e.Name, data)
			} else {
				err = b.bot.SendFile(ctx, chat, e.Name, e.Mime, data)
			}
		}
		if err != nil {
			slog.Warn("sending file failed", "name", e.Name, "err", err)
			b.say(ctx, chat, "文件发送失败（"+e.Name+"）："+short(err.Error()))
		}
	}
}

// startTyping shows "typing…" while the turn runs: Telegram clears it after five seconds, so it is repeated until the
// reply or an error arrives (or two minutes pass).
func (b *Bridge) startTyping(ctx context.Context, chat int64) {
	b.stopTyping(chat)
	tctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	b.mu.Lock()
	b.typing[chat] = cancel
	b.mu.Unlock()
	go func() {
		for {
			b.bot.Typing(tctx, chat)
			select {
			case <-tctx.Done():
				return
			case <-time.After(4 * time.Second):
			}
		}
	}()
}

func (b *Bridge) stopTyping(chat int64) {
	b.mu.Lock()
	cancel := b.typing[chat]
	delete(b.typing, chat)
	b.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}
