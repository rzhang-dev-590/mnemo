package engine

import (
	"context"
	"log/slog"
	"strings"

	"mnemo/internal/speech"
)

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
