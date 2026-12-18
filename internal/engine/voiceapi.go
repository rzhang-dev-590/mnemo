package engine

import (
	"context"
	"path/filepath"
	"strings"

	"mnemo/internal/speech"
)

// Voice over the client API. A client sends a recording as an ordinary upload (POST /v1/files with an audio file) and
// is told what the server heard; replies that are spoken arrive as "file" events with voice=true, and the "text" event of
// that turn says spoken=true (and voice_only=true when TTS_TEXT is off, meaning the text is only a transcript).

// outboxVoice delivers audio to the API client: stored for download, announced as a voice file event.
func (a *App) outboxVoice(chat int64, opts TurnOpts) voiceFn {
	return func(_ context.Context, name string, data []byte) error {
		mt := "audio/mpeg"
		if strings.HasSuffix(name, ".ogg") {
			mt = "audio/ogg"
		}
		id := a.out.add(chat, OutFile{Name: name, Mime: mt, Data: data})
		opts.emitTurn(TurnEvent{Kind: EvFile, Name: name, Mime: mt, Size: len(data), FileID: id, Voice: true})
		return nil
	}
}

// voiceover is the API counterpart of what a Telegram turn does after the reply: the user's request ("发条语音", "别发语音")
// wins, otherwise TTS_MODE decides (see wantVoice). It never fails the turn; the text reply always goes out.
func (a *App) voiceover(chat int64, userText string, voiceIn bool) func(context.Context, Reply, voiceFn) (bool, bool) {
	return func(ctx context.Context, r Reply, send voiceFn) (bool, bool) {
		voiced := r.VoiceSent
		if a.tts == nil || send == nil {
			return voiced, false
		}
		ask := voiceAsk(userText)
		out := false
		switch {
		case r.VoiceSent || ask < 0 || r.Text == "":
		case ask > 0:
			out = true
		default:
			out = a.wantVoiceCan(true, voiceIn, voiceCue{User: userText, Reply: r.Text, Streak: a.streak(chat), Lean: r.VoiceLean})
		}
		only := false
		if out {
			line := r.Text
			if ask > 0 {
				if clean := speech.CleanForSpeech(line, 0); len([]rune(clean)) > a.cfg.TTSMaxChars {
					line = leadForSpeech(clean, a.cfg.TTSMaxChars) // asked for, but long: read the beginning, keep the full text
					voiced = a.speakVia(ctx, chat, line, r.VoiceName, send)
					a.notePlay(chat, voiced)
					return voiced, false
				}
			}
			voiced = a.speakVia(ctx, chat, line, r.VoiceName, send)
			only = voiced && !a.cfg.TTSText
		}
		a.notePlay(chat, voiced)
		return voiced, only
	}
}

// isAudioUpload tells a recording from other files by its type or, failing that, its extension.
func isAudioUpload(mime, name string) bool {
	if strings.HasPrefix(mime, "audio/") {
		return true
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".ogg", ".oga", ".opus", ".mp3", ".m4a", ".wav", ".flac", ".aac":
		return true
	}
	return false
}
