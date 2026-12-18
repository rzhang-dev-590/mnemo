package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadWithModels(t *testing.T, file string, extra map[string]string) (*Config, error) {
	t.Helper()
	dir := t.TempDir()
	if file != "" {
		if err := os.WriteFile(filepath.Join(dir, "models.json"), []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{"DATA_DIR": dir, "LLM_BASE_URL": "https://a.example/v1", "LLM_API_KEY": "KA", "LLM_MODEL": "m0",
		"LLM_EXTRA_BODY": `{"thinking":{"type":"disabled"}}`, "EMBED_BASE_URL": "http://e", "EMBED_MODEL": "e"}
	for k, v := range extra {
		env[k] = v
	}
	return Load(func(k string) string { return env[k] })
}

func TestNoModelsFileMeansOnlyTheLLMBackend(t *testing.T) {
	c, err := loadWithModels(t, "", nil)
	if err != nil || len(c.Models) != 0 || c.DefaultModel != DefaultModelName {
		t.Fatalf("%v %+v", err, c.Models)
	}
}

func TestModelsFileEntriesInheritOnlyWhatIsSafe(t *testing.T) {
	c, err := loadWithModels(t, `{"models":[
	  {"name":"same-provider","model":"m1"},
	  {"name":"gemini","label":"Gemini","base_url":"https://g.example/openai/","api_key_env":"GKEY","model":"g1","extra_body":{"reasoning_effort":"low"},"timeout_seconds":60}]}`,
		map[string]string{"GKEY": "KG"})
	if err != nil || len(c.Models) != 2 {
		t.Fatalf("%v %+v", err, c.Models)
	}
	s, g := c.Models[0], c.Models[1]
	if s.BaseURL != "https://a.example/v1" || s.APIKey != "KA" || s.Model != "m1" || s.ExtraBody != nil {
		t.Fatalf("a second model at the same provider reuses its URL and key but never its extra body: %+v", s)
	}
	if g.BaseURL != "https://g.example/openai" || g.APIKey != "KG" || g.Label != "Gemini" || g.Timeout.Seconds() != 60 || g.ExtraBody["reasoning_effort"] != "low" {
		t.Fatalf("%+v", g)
	}
}

func TestModelsFileMistakesAreRefusedLoudly(t *testing.T) {
	for name, tc := range map[string]struct{ file, want string }{
		"bad json":      {`{"models":[`, "models.json"},
		"unknown field": {`{"models":[{"name":"x","model":"m","modle":"typo"}]}`, "unknown field"},
		"reserved name": {`{"models":[{"name":"default","model":"m"}]}`, "cannot be redefined"},
		"duplicate":     {`{"models":[{"name":"x","model":"m"},{"name":"x","model":"n"}]}`, "duplicate"},
		"bad name":      {`{"models":[{"name":"has space","model":"m"}]}`, "must be letters"},
		"no model":      {`{"models":[{"name":"x"}]}`, "model is required"},
		"unset key env": {`{"models":[{"name":"x","model":"m","api_key_env":"NOPE"}]}`, "NOPE is not set"},
	} {
		if _, err := loadWithModels(t, tc.file, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
}

func TestDefaultModelMustExist(t *testing.T) {
	c, err := loadWithModels(t, `{"models":[{"name":"x","model":"m"}]}`, map[string]string{"DEFAULT_MODEL": "x", "API_ADDR": ":1", "API_KEY": "k"})
	if err != nil || len(c.Validate()) != 0 {
		t.Fatalf("%v %v", err, c.Validate())
	}
	c, _ = loadWithModels(t, "", map[string]string{"DEFAULT_MODEL": "ghost", "API_ADDR": ":1", "API_KEY": "k"})
	if errs := c.Validate(); len(errs) != 1 || !strings.Contains(errs[0], "ghost") {
		t.Fatalf("%v", errs)
	}
}
