package engine

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mnemo/internal/config"
	"mnemo/internal/llm"
	"mnemo/internal/testutil"
)

func postFile(t *testing.T, srv *httptest.Server, query, field, name, ctype string, data []byte, text string) *http.Response {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if field != "" {
		h := map[string][]string{"Content-Disposition": {`form-data; name="` + field + `"; filename="` + name + `"`}}
		if ctype != "" {
			h["Content-Type"] = []string{ctype}
		}
		pw, _ := mw.CreatePart(h)
		pw.Write(data)
	}
	if text != "" {
		mw.WriteField("text", text)
	}
	mw.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/v1/files"+query, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestUploadedDocumentGoesToThePluginAndIsAnnouncedOnTheStream(t *testing.T) {
	p := newFilePlugin(t, 200, `{"text":"已保存到开发容器：/workspace/ai/inbox/proj.zip（3 B）"}`)
	chat := &testutil.Chat{Replies: []string{"收到，我来解压。"}}
	_, srv, _ := newToolApp(t, chat, nil, func(c *config.Config) { c.PluginURLs = []string{p.URL} })
	s := openStream(t, srv, "?chat=alice", nil)
	resp := postFile(t, srv, "?chat=alice", "file", "proj.zip", "application/zip", []byte("abc"), "帮我看看")
	if resp.StatusCode != 202 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d %s", resp.StatusCode, b)
	}
	n, u, r := s.next(), s.next(), s.next()
	if n.Kind != EvNotice || !strings.Contains(n.Text, "/workspace/ai/inbox/proj.zip") {
		t.Fatalf("receipt: %+v", n)
	}
	if u.Kind != EvUser || !strings.Contains(u.Text, "帮我看看") || !strings.Contains(u.Text, "proj.zip") {
		t.Fatalf("user: %+v", u)
	}
	if r.Kind != EvText || r.Text != "收到，我来解压。" {
		t.Fatalf("reply: %+v", r)
	}
	if ctx := p.got[0]["context"].(map[string]any); ctx["channel"] != "api" || p.got[0]["name"] != "proj.zip" {
		t.Fatalf("plugin was told %v", p.got[0])
	}
}

func TestUploadWithoutAReceiverIsRefusedBeforeAnyTurn(t *testing.T) {
	chat := &testutil.Chat{}
	_, srv, st := newToolApp(t, chat, nil, nil)
	resp := postFile(t, srv, "?chat=a", "file", "a.zip", "application/zip", []byte("abc"), "")
	if resp.StatusCode != 502 || len(chat.Calls) != 0 {
		t.Fatalf("status %d, model calls %d", resp.StatusCode, len(chat.Calls))
	}
	_ = st
}

func TestUploadedImageIsReadByTheVisionModel(t *testing.T) {
	chat := &testutil.Chat{Replies: []string{"这是一只猫。"}}
	vision := &testutil.Chat{Replies: []string{"转写：一只猫的照片"}}
	_, srv, _ := newToolApp(t, chat, vision, nil)
	s := openStream(t, srv, "?chat=a", nil)
	png := []byte("\x89PNG\r\n\x1a\n0000")
	if resp := postFile(t, srv, "?chat=a", "file", "cat.png", "", png, "这是什么"); resp.StatusCode != 202 { // type sniffed from the bytes
		t.Fatalf("status %d", resp.StatusCode)
	}
	if u := s.next(); u.Kind != EvUser || !strings.Contains(u.Text, "一只猫的照片") || !strings.Contains(u.Text, "这是什么") {
		t.Fatalf("%+v", u)
	}
	if r := s.next(); r.Text != "这是一只猫。" {
		t.Fatalf("%+v", r)
	}
	// without a vision backend the upload is refused up front
	_, srv2, _ := newToolApp(t, &testutil.Chat{}, nil, nil)
	if resp := postFile(t, srv2, "", "file", "cat.png", "image/png", png, ""); resp.StatusCode != 409 {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestUploadValidation(t *testing.T) {
	_, srv, _ := newToolApp(t, &testutil.Chat{}, nil, nil)
	if resp := postFile(t, srv, "", "", "", "", nil, "只有文字"); resp.StatusCode != 400 {
		t.Fatalf("no file field: %d", resp.StatusCode)
	}
	if resp := postFile(t, srv, "", "file", "empty.txt", "text/plain", nil, ""); resp.StatusCode != 400 {
		t.Fatalf("empty file: %d", resp.StatusCode)
	}
	req, _ := http.NewRequest("POST", srv.URL+"/v1/files", strings.NewReader("x"))
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 401 {
		t.Fatalf("no key: %d", resp.StatusCode)
	}
}

func TestToolFileOnAnAPITurnIsDownloadable(t *testing.T) {
	docx := []byte("PK-fake-docx")
	p := newFakePlugin(t, "", pluginTools)
	p.handler = func(string, map[string]any) (int, any) {
		return 200, map[string]any{"text": "已生成", "notify": "正在排版…", "files": []map[string]any{
			{"name": "../周报 final.docx", "mime": "application/vnd.openxmlformats-officedocument.wordprocessingml.document", "data": base64.StdEncoding.EncodeToString(docx)},
		}}
	}
	chat := &testutil.ToolChat{Script: []llm.Result{callTool("make_doc", `{"title":"周报"}`), {Text: "做好了。"}}}
	_, srv, _ := newToolApp(t, chat, nil, func(c *config.Config) { c.PluginURLs, c.MaxToolRounds = []string{p.URL}, 4 })
	s := openStream(t, srv, "?chat=a", nil)
	postMessage(t, srv, `{"text":"写周报","chat":"a"}`)
	var file TurnEvent
	var kinds []TurnEventKind
	for len(kinds) < 6 {
		e := s.next()
		kinds = append(kinds, e.Kind)
		if e.Kind == EvFile {
			file = e
		}
		if e.Kind == EvText {
			break
		}
	}
	want := []TurnEventKind{EvUser, EvToolCall, EvNotice, EvToolResult, EvFile, EvText}
	if len(kinds) != len(want) {
		t.Fatalf("events %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("events %v, want %v", kinds, want)
		}
	}
	if file.Name != "周报 final.docx" || file.FileID == "" || file.Size != len(docx) {
		t.Fatalf("file event: %+v", file)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/v1/files/"+file.FileID, nil)
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !bytes.Equal(got, docx) || !strings.Contains(resp.Header.Get("Content-Type"), "wordprocessingml") ||
		!strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment") || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("download: %d %q %v", resp.StatusCode, got, resp.Header)
	}
	if body := p.last.Load().(map[string]any); body["context"].(map[string]any)["channel"] != "api" {
		t.Fatalf("plugin was told %v", body)
	}
	// unknown ids and missing keys
	for path, want := range map[string]int{"/v1/files/" + strings.Repeat("0", 32): 404} {
		rq, _ := http.NewRequest("GET", srv.URL+path, nil)
		rq.Header.Set("Authorization", "Bearer secret")
		if rs, _ := http.DefaultClient.Do(rq); rs.StatusCode != want {
			t.Fatalf("%s: %d", path, rs.StatusCode)
		}
	}
	rq, _ := http.NewRequest("GET", srv.URL+"/v1/files/"+file.FileID, nil)
	if rs, _ := http.DefaultClient.Do(rq); rs.StatusCode != 401 {
		t.Fatalf("download without a key: %d", rs.StatusCode)
	}
}

func TestOutboxIsBoundedAndExpires(t *testing.T) {
	now := time.Unix(1000, 0)
	o := newOutbox(func() time.Time { return now })
	first := o.add(1, OutFile{Name: "a", Data: []byte("x")})
	for i := 0; i < outboxMaxFiles; i++ {
		o.add(1, OutFile{Name: "f", Data: []byte("x")})
	}
	if _, ok := o.get(first); ok {
		t.Fatal("the oldest file must be evicted once the count cap is reached")
	}
	keep := o.add(1, OutFile{Name: "k", Data: make([]byte, outboxMaxBytes/2)})
	o.add(1, OutFile{Name: "big", Data: make([]byte, outboxMaxBytes/2+10)})
	if _, ok := o.get(keep); ok {
		t.Fatal("the byte cap must evict the oldest files")
	}
	id := o.add(1, OutFile{Name: "late", Data: []byte("x")})
	now = now.Add(outboxTTL + time.Second)
	if _, ok := o.get(id); ok {
		t.Fatal("files must expire after the TTL")
	}
}
