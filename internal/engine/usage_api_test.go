package engine

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mnemo/internal/config"
	"mnemo/internal/llm"
)

func usageBackend(t *testing.T) llm.Completer {
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"好的。"}}],"usage":{"prompt_tokens":100,"completion_tokens":7,"prompt_cache_hit_tokens":60,"prompt_cache_miss_tokens":40,"completion_tokens_details":{"reasoning_tokens":3}}}`))
	}))
	t.Cleanup(b.Close)
	return llm.New(config.Endpoint{BaseURL: b.URL, Model: "m", Timeout: 5 * time.Second})
}

func TestAPIReportsRealUsage(t *testing.T) {
	_, srv, _ := newToolApp(t, usageBackend(t), nil, nil)
	resp := post(t, srv, "secret", `{"messages":[{"role":"user","content":"hi"}]}`)
	var out struct {
		Usage struct {
			Prompt, Completion, Total int
			Hit                       int `json:"prompt_cache_hit_tokens"`
			Details                   struct {
				Reasoning int `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
		}
	}
	b, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	var raw map[string]map[string]any
	json.Unmarshal(b, &raw)
	u := raw["usage"]
	if u["prompt_tokens"] != 100.0 || u["completion_tokens"] != 7.0 || u["total_tokens"] != 107.0 || u["prompt_cache_hit_tokens"] != 60.0 {
		t.Fatalf("usage: %s", b)
	}
	if out.Usage.Details.Reasoning != 3 {
		t.Fatalf("reasoning tokens missing: %s", b)
	}
}

func TestAPIStreamClosingChunkCarriesUsage(t *testing.T) {
	app, srv, _ := newToolApp(t, usageBackend(t), nil, nil)
	resp := post(t, srv, "secret", `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	var usage map[string]any
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		d, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok || d == "[DONE]" {
			continue
		}
		var c struct{ Usage map[string]any }
		json.Unmarshal([]byte(d), &c)
		if c.Usage != nil {
			usage = c.Usage
		}
	}
	app.Wait()
	if usage["prompt_tokens"] != 100.0 || usage["completion_tokens"] != 7.0 {
		t.Fatalf("usage in the last chunk: %v", usage)
	}
}

func TestRawModelReportsUsage(t *testing.T) {
	_, srv, _ := newToolApp(t, usageBackend(t), nil, nil)
	resp := post(t, srv, "secret", `{"model":"mnemo-raw","messages":[{"role":"user","content":"hi"}]}`)
	var raw map[string]map[string]any
	b, _ := io.ReadAll(resp.Body)
	json.Unmarshal(b, &raw)
	if raw["usage"]["total_tokens"] != 107.0 {
		t.Fatalf("%s", b)
	}
}
