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

func TestUsageEndpointReportsTotalsAndCost(t *testing.T) {
	_, srv, _ := newToolApp(t, usageBackend(t), nil, func(c *config.Config) {
		c.PriceHit, c.PriceMiss, c.PriceOut, c.PriceCurrency = 0.5, 2, 8, "元"
	})
	post(t, srv, "secret", `{"messages":[{"role":"user","content":"hi"}]}`)
	get := func(key string) (int, map[string]any) {
		req, _ := http.NewRequest("GET", srv.URL+"/v1/usage", nil)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	if code, _ := get(""); code != 401 {
		t.Fatalf("no key: %d", code)
	}
	code, out := get("secret")
	chat, _ := out["kinds"].(map[string]any)["chat"].(map[string]any)
	if code != 200 || chat == nil || chat["calls"].(float64) != 1 || chat["hit"].(float64) != 60 || chat["miss"].(float64) != 40 || chat["out"].(float64) != 7 || chat["reasoning"].(float64) != 3 {
		t.Fatalf("%d %v", code, out)
	}
	want := (60*0.5 + 40*2 + 7*8) / 1e6
	if got := chat["cost"].(float64); got < want-1e-12 || got > want+1e-12 {
		t.Fatalf("cost %v, want %v", got, want)
	}
	if out["currency"] != "元" {
		t.Fatalf("currency %v", out["currency"])
	}
}
