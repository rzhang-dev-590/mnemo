package engine

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"mnemo/internal/testutil"
)

func TestWebPageIsServedWithoutKeyButItsAPICallsNeedOne(t *testing.T) {
	_, srv, _ := newToolApp(t, &testutil.Chat{Replies: []string{"好"}}, nil, nil)
	for path, want := range map[string]string{"/": "text/html", "/ui/app.js": "text/javascript", "/ui/app.css": "text/css"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), want) || len(b) == 0 {
			t.Fatalf("%s: %d %q", path, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
		csp := resp.Header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "unsafe-inline") || strings.Contains(csp, "unsafe-eval") {
			t.Fatalf("%s: weak CSP %q", path, csp)
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s: missing nosniff", path)
		}
	}
	for _, path := range []string{"/ui/nope.js", "/ui/index.html.bak", "/other"} {
		if resp, _ := http.Get(srv.URL + path); resp.StatusCode != 404 {
			t.Fatalf("%s -> %d, want 404", path, resp.StatusCode)
		}
	}
	if resp, _ := http.Get(srv.URL + "/v1/history"); resp.StatusCode != 401 {
		t.Fatalf("history without a key -> %d", resp.StatusCode)
	}
}

func TestWebPageHasNoInlineScriptAndUsesOnlyKnownEndpoints(t *testing.T) {
	html, _ := webFiles.ReadFile("web/index.html")
	if strings.Contains(string(html), "onclick=") || strings.Contains(strings.ReplaceAll(string(html), `<script src="/ui/app.js"></script>`, ""), "<script") {
		t.Fatal("the CSP forbids inline scripts; keep all code in app.js")
	}
	js, _ := webFiles.ReadFile("web/app.js")
	for _, ep := range []string{"/v1/history", "/v1/messages", "/v1/stream", "/v1/command", "/v1/files"} {
		if !strings.Contains(string(js), ep) {
			t.Errorf("app.js does not use %s", ep)
		}
	}
	if strings.Contains(string(js), "innerHTML") {
		t.Fatal("model and tool text must be inserted with textContent, never as HTML")
	}
}
