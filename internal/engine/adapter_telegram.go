// Telegram frontend: update parsing, attachment download, the command menu, per-turn delivery. The engine
// (RespondTools and friends) knows only a Channel and never imports this file's types.
package engine

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"mnemo/internal/speech"
	"mnemo/internal/telegram"
)

// commandMenu is what Telegram shows when the user types "/" or taps the menu button. Commands that change
// a lot at once (/consolidate, /reembed) or need an argument to be useful (/unpin) stay out of it so that a
// stray tap does nothing heavy; /help lists everything. Every entry must also appear in help (tested).
var commandMenu = []telegram.BotCommand{
	{Command: "help", Description: "查看所有命令"},
	{Command: "memory", Description: "查看记忆（后面加关键词可检索）"},
	{Command: "forget", Description: "删除一条记忆：/forget <id>"},
	{Command: "edit", Description: "修改一条记忆：/edit <id> <新内容>"},
	{Command: "profile", Description: "查看核心档案"},
	{Command: "learning", Description: "查看学习进度"},
	{Command: "pin", Description: "把我刚才的回复固定为说话风格示例"},
	{Command: "pins", Description: "查看风格示例"},
	{Command: "style", Description: "风格笔记、复盘与审批"},
	{Command: "status", Description: "后端、记忆与 token 用量"},
	{Command: "balance", Description: "DeepSeek 账户余额"},
	{Command: "plugins", Description: "查看插件工具"},
	{Command: "visiontest", Description: "检测读图模型是否真的能读图"},
	{Command: "model", Description: "查看或切换这个对话用的模型"},
	{Command: "voice", Description: "语音回复：on / auto / weighted / off"},
}

// CommandSetter is implemented by the real Telegram client; test fakes may skip it.
type CommandSetter interface {
	SetCommands(ctx context.Context, chat int64, cmds []telegram.BotCommand) error
}

func (a *App) registerCommands(ctx context.Context) {
	cs, ok := a.tg.(CommandSetter)
	if !ok {
		return
	}
	for id := range a.cfg.AllowedIDs {
		if err := cs.SetCommands(ctx, id, commandMenu); err != nil {
			slog.Warn("cannot publish the command menu", "chat", id, "err", err)
		}
	}
}

// Messenger is the part of the Telegram client the bot needs (fakeable in tests).
type Messenger interface {
	Channel
	Updates(ctx context.Context, offset int64, timeoutSec int) ([]telegram.Update, error)
	Download(ctx context.Context, fileID string) ([]byte, error)
}

// Channel is all the engine side of the bot knows about a frontend: it can send text and show "typing". Anything
// else (files, voice, rich text) is an optional capability found by type assertion, see FileSender, VoiceSender and
// RichSender. Telegram-only things (polling, downloading attachments, the command menu) go through Messenger instead.

func (a *App) safeHandle(ctx context.Context, u telegram.Update) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("panic while handling update", "panic", r)
		}
	}()
	a.Handle(ctx, u)
}

// Handle processes one Telegram update.
func (a *App) Handle(ctx context.Context, u telegram.Update) {
	m := u.Message
	if m == nil || m.Chat.Type != "private" {
		return
	}
	chat := m.Chat.ID
	var uid int64
	if m.From != nil {
		uid = m.From.ID
	}
	if len(a.cfg.AllowedIDs) == 0 {
		a.send(ctx, chat, fmt.Sprintf("尚未配置白名单。你的用户 ID 是 %d，请把它写入 ALLOWED_USER_IDS 后重启。", uid))
		return
	}
	if !a.cfg.AllowedIDs[uid] {
		return
	}
	text := strings.TrimSpace(m.Text)
	if text == "" {
		text = strings.TrimSpace(m.Caption)
	}
	fileID, mime := "", "image/jpeg"
	var doc *telegram.Document // a non-image file: stored by a plugin, not shown to the model
	if len(m.Photo) > 0 {
		fileID = m.Photo[len(m.Photo)-1].FileID
	} else if m.Document != nil && strings.HasPrefix(m.Document.MimeType, "image/") {
		fileID, mime = m.Document.FileID, m.Document.MimeType
	} else if m.Document != nil {
		doc = m.Document
	}

	var voice *telegram.Voice // a voice note (or audio file): transcribed first, then handled like typed text
	if m.Voice != nil {
		voice = m.Voice
	} else if m.Audio != nil && strings.HasPrefix(m.Audio.MimeType, "audio/") {
		voice = m.Audio
	}

	if text != "" || fileID != "" || doc != nil || voice != nil {
		kind := "text"
		switch {
		case strings.HasPrefix(text, "/") && fileID == "" && doc == nil && voice == nil:
			kind = "command"
		case voice != nil:
			kind = "voice"
		case fileID != "":
			kind = "image"
		case doc != nil:
			kind = "file"
		}
		a.emit("user_message", chat, map[string]any{"kind": kind}) // before the chat lock: a long running turn must not delay it
	}
	l := a.chatLock(chat)
	l.Lock()
	defer l.Unlock()
	a.touch(chat)
	defer a.touch(chat)
	switch {
	case strings.HasPrefix(text, "/") && fileID == "" && doc == nil && voice == nil:
		a.command(ctx, chat, text)
	case text != "" || fileID != "" || doc != nil || voice != nil:
		if voice != nil {
			var ok bool
			if text, ok = a.receiveVoice(ctx, chat, voice, text); !ok {
				return
			}
		}
		if doc != nil {
			var ok bool
			if text, ok = a.receiveDoc(ctx, chat, doc, text); !ok {
				return
			}
		}
		a.turn(ctx, chat, text, fileID, mime, voice != nil)
	}
}

// receiveVoice downloads and transcribes a voice note, shows the user what was heard (so a misheard word is
// visible) and returns the text to answer. A caption is kept in front of the transcript.
func (a *App) receiveVoice(ctx context.Context, chat int64, v *telegram.Voice, caption string) (string, bool) {
	if a.stt == nil {
		a.send(ctx, chat, "当前没有启用语音识别（设置 STT_ENABLED=true 以及 STT_BASE_URL / STT_MODEL）")
		return "", false
	}
	a.tg.Typing(ctx, chat)
	data, err := a.tg.Download(ctx, v.FileID)
	if err != nil {
		a.send(ctx, chat, "下载语音失败："+truncate(err.Error(), 200))
		return "", false
	}
	heard, err := a.stt.Transcribe(ctx, data, "voice"+audioExt(v.MimeType), a.cfg.STTLanguage)
	if err != nil {
		slog.Warn("transcription failed", "err", err)
		a.send(ctx, chat, "语音识别失败："+truncate(err.Error(), 200))
		return "", false
	}
	if heard == "" {
		a.send(ctx, chat, "没听清，请再说一次")
		return "", false
	}
	a.send(ctx, chat, "🎤 "+heard)
	if caption != "" {
		heard = caption + "\n" + heard
	}
	return heard, true
}

func audioExt(mime string) string {
	switch strings.ToLower(mime) {
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "audio/mp4", "audio/x-m4a", "audio/m4a", "audio/aac":
		return ".m4a"
	case "audio/wav", "audio/x-wav", "audio/wave":
		return ".wav"
	case "audio/flac":
		return ".flac"
	default:
		return ".ogg" // Telegram voice notes are OGG/Opus
	}
}

const (
	ttsOff int32 = iota
	ttsAuto
	ttsAlways
	ttsWeighted // spoken with a probability, see voicepick.go
)

// wantVoice reports whether this turn's reply should also (or only) be spoken.
func (a *App) wantVoice(voiceIn bool, c voiceCue) bool {
	return a.wantVoiceCan(a.voiceReady(), voiceIn, c)
}

// wantVoiceCan is wantVoice for a turn whose delivery can (or cannot) carry audio.
func (a *App) wantVoiceCan(can, voiceIn bool, c voiceCue) bool {
	if a.tts == nil || !can {
		return false
	}
	switch a.ttsMode.Load() {
	case ttsAlways:
		return true
	case ttsAuto:
		return voiceIn
	case ttsWeighted:
		w := a.cfg.TTSWeightText
		if voiceIn {
			w = a.cfg.TTSWeightVoice
		}
		c.Adapt = a.cfg.TTSAdapt
		if c.Adapt && len([]rune(c.Reply)) > a.cfg.TTSMaxChars {
			return false // too long to read out; speak() would refuse it anyway
		}
		return a.roll() < voiceProb(w, c, 2*a.roll()-1) // each reply rolls on its own
	}
	return false
}

// speak sends text as a voice message and reports whether it did. It never fails the turn: on any problem the
// caller still has the text reply.
func (a *App) speak(ctx context.Context, chat int64, text, voice string) bool {
	vs, ok := a.channel().(VoiceSender)
	if !ok {
		return false
	}
	a.channel().Typing(ctx, chat)
	return a.speakVia(ctx, chat, text, voice, func(ctx context.Context, name string, data []byte) error { return vs.SendVoice(ctx, chat, name, data) })
}

// voiceFn delivers one audio message.
type voiceFn = func(ctx context.Context, name string, data []byte) error

// speakVia synthesizes text and hands the audio to send.
func (a *App) speakVia(ctx context.Context, chat int64, text, voice string, send voiceFn) bool {
	clean := speech.CleanForSpeech(text, a.cfg.TTSMaxChars)
	if clean == "" || send == nil || a.tts == nil {
		return false
	}
	format := a.cfg.TTSFormat
	if format == "" {
		format = "mp3"
	}
	if voice == "" {
		voice = a.cfg.TTSVoice
	}
	audio, err := a.tts.Synthesize(ctx, clean, voice, format)
	if err != nil {
		slog.Warn("speech synthesis failed", "err", err)
		return false
	}
	ext := ".mp3"
	if format == "opus" {
		ext = ".ogg"
	}
	if err := send(ctx, "reply"+ext, audio); err != nil {
		slog.Warn("sending voice failed", "err", err)
		return false
	}
	return true
}

// ---------------------------------------------------------------- one Telegram turn

func (a *App) turn(ctx context.Context, chat int64, text, fileID, mime string, voiceIn bool) {
	replied := true // every path says something to the user (an error notice counts), except an empty model reply
	defer func() { a.emit("turn_done", chat, map[string]any{"origin": "user", "replied": replied}) }()
	a.channel().Typing(ctx, chat)
	var imgs []Image
	if fileID != "" {
		if a.vision == nil {
			a.send(ctx, chat, errVisionOff.Error())
			return
		}
		data, err := a.tg.Download(ctx, fileID)
		if err != nil {
			a.send(ctx, chat, "下载图片失败："+truncate(err.Error(), 200))
			return
		}
		imgs = []Image{{Data: data, Mime: mime}}
	}
	r, err := a.RespondTools(ctx, chat, text, imgs, TurnOpts{Deliver: a.canSendFiles(), Voice: a.voiceReady()})
	if err != nil {
		slog.Warn("turn failed", "err", err)
		a.send(ctx, chat, "出错了："+truncate(err.Error(), 200))
		return
	}
	replied = r.Text != "" || len(r.Files) > 0 || r.VoiceSent
	// What the user asked for wins ("发条语音" always speaks, "别发语音" never does); otherwise the mode decides.
	// She already spoke on her own (send_voice): do not read the text out again.
	ask := voiceAsk(text)
	voiceOut := false
	switch {
	case r.VoiceSent || ask < 0 || r.Text == "":
	case ask > 0:
		voiceOut = a.voiceReady()
	default:
		voiceOut = a.wantVoice(voiceIn, voiceCue{User: text, Reply: r.Text, Streak: a.streak(chat), Lean: r.VoiceLean})
	}
	spoke, voiced := false, r.VoiceSent
	if voiceOut {
		line := r.Text
		if ask > 0 && len([]rune(speech.CleanForSpeech(line, 0))) > a.cfg.TTSMaxChars {
			line = leadForSpeech(speech.CleanForSpeech(line, 0), a.cfg.TTSMaxChars) // requested but long: read the beginning
			a.sendReply(ctx, chat, r.Text)
			voiced = a.speak(ctx, chat, line, r.VoiceName)
			a.notePlay(chat, voiced)
			a.deliverFiles(ctx, chat, r.Files)
			return
		}
		if !a.cfg.TTSText {
			spoke = a.speak(ctx, chat, line, r.VoiceName) // voice only; fall back to text when speaking is not possible
			voiced = spoke
		}
	}
	if !spoke && r.Text != "" {
		a.sendReply(ctx, chat, r.Text)
		if voiceOut && a.cfg.TTSText {
			voiced = a.speak(ctx, chat, r.Text, r.VoiceName)
		}
	}
	a.notePlay(chat, voiced)
	a.deliverFiles(ctx, chat, r.Files)
}

// deliverFiles uploads the files a tool produced during the turn.
func (a *App) deliverFiles(ctx context.Context, chat int64, files []OutFile) {
	fs, ok := a.channel().(FileSender)
	if !ok {
		return
	}
	for _, f := range files {
		a.channel().Typing(ctx, chat)
		if err := fs.SendFile(ctx, chat, f.Name, f.Mime, f.Data); err != nil {
			slog.Warn("sending file failed", "name", f.Name, "err", err)
			a.send(ctx, chat, "文件发送失败（"+f.Name+"）："+truncate(err.Error(), 200))
		}
	}
}

// pollTelegram long-polls Telegram and handles each update in its own goroutine until ctx ends.
func (a *App) pollTelegram(ctx context.Context, offset int64) {
	slog.Info("bot started", "allowed_users", len(a.cfg.AllowedIDs))
	a.goBG(func() { a.registerCommands(ctx) })
	for ctx.Err() == nil {
		ups, err := a.tg.Updates(ctx, offset, 50)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			slog.Warn("polling error", "err", err)
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
			continue
		}
		for _, u := range ups {
			offset = max(offset, u.UpdateID+1)
			u := u
			a.goBG(func() { a.safeHandle(ctx, u) })
		}
		if len(ups) > 0 {
			if err := a.st.SetOffset(offset); err != nil {
				slog.Warn("saving offset failed", "err", err)
			}
		}
		a.heartbeat()
	}
}
