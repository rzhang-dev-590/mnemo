package engine

import (
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
)

// Files over the client API.
//
//	POST /v1/files?chat=<key>   multipart form: file=<the file>, text=<optional caption>
//	    An image is read by the vision model like one sent on Telegram. Anything else goes to the plugin servers
//	    (mnemo-plugin puts it in the dev container's inbox) and the model is told where it went. Answers 202; the turn
//	    runs on the server and is followed on GET /v1/stream, where a "notice" event carries the receipt.
//	GET  /v1/files/{id}         download a file a tool produced; the id comes from the "file" event
//
// Downloads are kept in memory for a day (see outbox.go).

func (a *App) apiFileUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, pluginMaxUpload+(1<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		apiError(w, 400, "send a multipart form with a \"file\" field (max 20 MB)")
		return
	}
	defer r.MultipartForm.RemoveAll()
	f, hdr, err := r.FormFile("file")
	if err != nil {
		apiError(w, 400, `the form has no "file" field`)
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, pluginMaxUpload+1))
	if err != nil || len(data) > pluginMaxUpload {
		apiError(w, 413, "file too large (max 20 MB)")
		return
	}
	if len(data) == 0 {
		apiError(w, 400, "file is empty")
		return
	}
	name := safeFileName(hdr.Filename)
	mt := hdr.Header.Get("Content-Type")
	if mt == "" || mt == "application/octet-stream" {
		mt = http.DetectContentType(data)
	}
	text := strings.TrimSpace(r.FormValue("text"))
	chat := a.chatKey(r, r.FormValue("chat"))

	var imgs []Image
	voiceIn, heard := false, ""
	switch {
	case isAudioUpload(mt, name):
		if a.stt == nil {
			apiError(w, 409, "当前没有启用语音识别（设置 STT_ENABLED=true 以及 STT_BASE_URL / STT_MODEL）")
			return
		}
		var err error
		if heard, err = a.stt.Transcribe(r.Context(), data, "voice"+audioExt(mt), a.cfg.STTLanguage); err != nil {
			slog.Warn("transcription failed", "err", err)
			apiError(w, 502, "语音识别失败："+truncate(err.Error(), 200))
			return
		}
		if heard = strings.TrimSpace(heard); heard == "" {
			apiError(w, 422, "没听清，请再说一次")
			return
		}
		voiceIn = true
		if text != "" {
			text += "\n" + heard
		} else {
			text = heard
		}
	case strings.HasPrefix(mt, "image/"):
		if a.vision == nil {
			apiError(w, 409, errVisionOff.Error())
			return
		}
		imgs = []Image{{Data: data, Mime: mt}}
	default:
		saved, err := a.forwardFileFrom(r.Context(), chat, "api", name, mt, data)
		if err != nil {
			apiError(w, 502, "保存文件失败："+truncate(err.Error(), 300))
			return
		}
		a.hub.publish(chat, TurnEvent{Kind: EvNotice, Text: "📥 " + saved}) // a receipt that does not depend on the model
		note := fmt.Sprintf("（用户发送了文件「%s」。%s）", name, saved)
		if text != "" {
			text += "\n\n" + note
		} else {
			text = note
		}
	}
	resp := map[string]any{"status": "accepted", "name": name}
	if voiceIn {
		resp["heard"] = heard // what the recording said, so the client can show it
	}
	writeJSON2(w, 202, resp)
	kind := "file"
	switch {
	case voiceIn:
		kind = "voice"
	case len(imgs) > 0:
		kind = "image"
	}
	a.runAPITurn(chat, text, imgs, voiceIn, kind)
}

func (a *App) apiFileDownload(w http.ResponseWriter, r *http.Request) {
	f, ok := a.out.get(r.PathValue("id"))
	if !ok {
		apiError(w, 404, "no such file (files are kept for 24 hours)")
		return
	}
	ct := f.Mime
	if ct == "" {
		ct = "application/octet-stream"
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": f.Name}))
	h.Set("Content-Length", fmt.Sprint(len(f.Data)))
	if _, err := w.Write(f.Data); err != nil {
		slog.Debug("file download interrupted", "err", err)
	}
}
