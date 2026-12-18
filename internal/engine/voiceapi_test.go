package engine

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"mnemo/internal/testutil"
)

func TestVoiceUploadIsTranscribedAnsweredAndSpokenOverTheAPI(t *testing.T) {
	app, srv, _ := newToolApp(t, &testutil.Chat{Replies: []string{"早呀，今天想学什么？"}}, nil, nil)
	stt, tts := &fakeSTT{text: "帮我讲讲特征值"}, &fakeTTS{}
	app.stt, app.tts = stt, tts
	app.cfg.TTSText, app.cfg.TTSFormat, app.cfg.TTSMaxChars, app.cfg.STTLanguage = true, "mp3", 500, "zh"
	app.ttsMode.Store(ttsAuto)
	s := openStream(t, srv, "?chat=alice", nil)

	resp := postFile(t, srv, "?chat=alice", "file", "v.ogg", "audio/ogg", []byte("OGG"), "")
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != 202 || out["heard"] != "帮我讲讲特征值" {
		t.Fatalf("%d %v", resp.StatusCode, out)
	}
	if stt.name != "voice.ogg" || stt.lang != "zh" {
		t.Fatalf("stt args %q %q", stt.name, stt.lang)
	}
	u, f, r := s.next(), s.next(), s.next()
	if u.Kind != EvUser || u.Text != "帮我讲讲特征值" {
		t.Fatalf("user: %+v", u)
	}
	if f.Kind != EvFile || !f.Voice || f.Mime != "audio/mpeg" || f.Name != "reply.mp3" {
		t.Fatalf("voice file: %+v", f)
	}
	if r.Kind != EvText || !r.Spoken || r.VoiceOnly || r.Text != "早呀，今天想学什么？" {
		t.Fatalf("reply: %+v", r)
	}
	if tts.input != "早呀，今天想学什么？" {
		t.Fatalf("spoke %q", tts.input)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/v1/files/"+f.FileID, nil)
	req.Header.Set("Authorization", "Bearer secret")
	dl, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer dl.Body.Close()
	if b, _ := io.ReadAll(dl.Body); string(b) != "AUDIO-mp3" || dl.Header.Get("Content-Type") != "audio/mpeg" {
		t.Fatalf("download %q %q", b, dl.Header.Get("Content-Type"))
	}
}

func TestTypedMessagesAreNotSpokenInAutoModeAndVoiceOnlyIsFlagged(t *testing.T) {
	app, srv, _ := newToolApp(t, &testutil.Chat{Replies: []string{"好", "好的"}}, nil, nil)
	app.stt, app.tts = &fakeSTT{text: "嗯"}, &fakeTTS{}
	app.cfg.TTSText, app.cfg.TTSFormat, app.cfg.TTSMaxChars = false, "mp3", 500
	app.ttsMode.Store(ttsAuto)
	s := openStream(t, srv, "?chat=bob", nil)

	apiDo(t, srv, "POST", "/v1/messages?chat=bob", "secret", `{"text":"你好"}`)
	u, r := s.next(), s.next()
	if u.Kind != EvUser || r.Kind != EvText || r.Spoken {
		t.Fatalf("typed text was spoken: %+v %+v", u, r)
	}

	postFile(t, srv, "?chat=bob", "file", "v.ogg", "audio/ogg", []byte("OGG"), "")
	var voice, text TurnEvent
	for i := 0; i < 3; i++ {
		switch e := s.next(); e.Kind {
		case EvFile:
			voice = e
		case EvText:
			text = e
		}
	}
	if !voice.Voice || !text.Spoken || !text.VoiceOnly {
		t.Fatalf("voice=%+v text=%+v", voice, text)
	}
}

func TestVoiceUploadNeedsSpeechRecognitionAndHearingSomething(t *testing.T) {
	chat := &testutil.Chat{}
	app, srv, _ := newToolApp(t, chat, nil, nil)
	if resp := postFile(t, srv, "?chat=a", "file", "v.ogg", "audio/ogg", []byte("OGG"), ""); resp.StatusCode != 409 {
		t.Fatalf("no STT -> %d", resp.StatusCode)
	}
	app.stt = &fakeSTT{text: "  "}
	if resp := postFile(t, srv, "?chat=a", "file", "v.ogg", "audio/ogg", []byte("OGG"), ""); resp.StatusCode != 422 {
		t.Fatalf("silence -> %d", resp.StatusCode)
	}
	if len(chat.Calls) != 0 {
		t.Fatal("no turn may run without words")
	}
}

func TestCommandListIsServed(t *testing.T) {
	_, srv, _ := newToolApp(t, &testutil.Chat{}, nil, nil)
	code, out := apiDo(t, srv, "GET", "/v1/commands", "secret", "")
	list, _ := out["data"].([]any)
	if code != 200 || len(list) != len(commandMenu) || !strings.Contains(jsonNumber(list[0]), "help") {
		t.Fatalf("%d %v", code, out)
	}
	if code, _ = apiDo(t, srv, "GET", "/v1/commands", "", ""); code != 401 {
		t.Fatalf("unauthenticated -> %d", code)
	}
}
