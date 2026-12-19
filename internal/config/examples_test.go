package config

import (
	"os"
	"strings"
	"testing"
)

// The shipped examples must stay loadable: they are what a new user copies.

func TestEnvExampleWorksWithJustTheKey(t *testing.T) {
	b, err := os.ReadFile("../../.env.example")
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"DATA_DIR": t.TempDir()}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("not KEY=VALUE: %q", line)
		}
		env[k] = v
	}
	if cfg, err := Load(func(k string) string { return env[k] }); err == nil && len(cfg.Validate()) == 0 {
		t.Fatal("without API_KEY the example must be refused")
	}
	env["API_KEY"], env["API_ADDR"] = "k", ":8088" // compose sets API_ADDR; the key is the only thing a user must add
	cfg, err := Load(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if errs := cfg.Validate(); len(errs) > 0 {
		t.Fatalf("the example plus an API key must be a valid configuration: %v", errs)
	}
	if cfg.Vision != nil || cfg.STT != nil || cfg.TTS != nil || cfg.SearchEnabled {
		t.Fatal("optional features must be off in the example")
	}
}

func TestModelsExampleIsValid(t *testing.T) {
	env := map[string]string{"GEMINI_API_KEY": "g"}
	ms, err := loadModels("../../examples/models.json", Endpoint{BaseURL: "https://a/v1", APIKey: "k", Model: "m"}, func(k string) string { return env[k] })
	if err != nil || len(ms) != 2 || ms[0].Name != "gemini" {
		t.Fatalf("%v %v", ms, err)
	}
}
