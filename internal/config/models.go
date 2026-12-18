package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Model is one chat backend a conversation can be switched to. The backend from LLM_* is always there under the name
// DefaultModelName; the others come from models.json, so adding a backend is adding an entry, not changing code.
type Model struct {
	Name  string
	Label string // shown in menus; the name when empty
	Endpoint
}

// DefaultModelName is the entry built from LLM_BASE_URL / LLM_API_KEY / LLM_MODEL / LLM_EXTRA_BODY.
const DefaultModelName = "default"

var modelNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,47}$`)

// modelsFile is the shape of models.json:
//
//	{"models": [
//	  {"name": "gemini", "label": "Gemini Flash",
//	   "base_url": "https://generativelanguage.googleapis.com/v1beta/openai",
//	   "api_key_env": "GEMINI_API_KEY", "model": "<model id>",
//	   "extra_body": {"reasoning_effort": "low"}, "timeout_seconds": 300}
//	]}
//
// base_url may be left out to reuse LLM_BASE_URL (and its key, unless api_key / api_key_env is given): a second model
// at the same provider. extra_body is never inherited, because what one provider accepts another rejects.
type modelsFile struct {
	Models []struct {
		Name           string         `json:"name"`
		Label          string         `json:"label"`
		BaseURL        string         `json:"base_url"`
		APIKey         string         `json:"api_key"`
		APIKeyEnv      string         `json:"api_key_env"`
		Model          string         `json:"model"`
		ExtraBody      map[string]any `json:"extra_body"`
		TimeoutSeconds float64        `json:"timeout_seconds"`
	} `json:"models"`
}

// loadModels reads the file at path (a missing file means no extra models) and checks every entry.
func loadModels(path string, base Endpoint, getenv func(string) string) ([]Model, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var f modelsFile
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields() // a misspelt field would otherwise silently do nothing
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	seen := map[string]bool{DefaultModelName: true}
	var out []Model
	for i, m := range f.Models {
		where := fmt.Sprintf("%s: entry %d", path, i+1)
		if !modelNameRe.MatchString(m.Name) {
			return nil, fmt.Errorf("%s: name %q must be letters, digits, . _ : - (at most 48 characters)", where, m.Name)
		}
		if m.Name == DefaultModelName {
			return nil, fmt.Errorf("%s: %q is the LLM_* backend and cannot be redefined", where, m.Name)
		}
		if seen[m.Name] {
			return nil, fmt.Errorf("%s: duplicate name %q", where, m.Name)
		}
		seen[m.Name] = true
		if strings.TrimSpace(m.Model) == "" {
			return nil, fmt.Errorf("%s (%s): model is required", where, m.Name)
		}
		ep := Endpoint{BaseURL: strings.TrimRight(strings.TrimSpace(m.BaseURL), "/"), Model: strings.TrimSpace(m.Model), ExtraBody: m.ExtraBody, Timeout: 300 * time.Second}
		if ep.BaseURL == "" {
			ep.BaseURL, ep.APIKey = base.BaseURL, base.APIKey
		}
		if m.TimeoutSeconds > 0 {
			ep.Timeout = time.Duration(m.TimeoutSeconds * float64(time.Second))
		}
		switch {
		case m.APIKeyEnv != "":
			if ep.APIKey = getenv(m.APIKeyEnv); ep.APIKey == "" {
				return nil, fmt.Errorf("%s (%s): environment variable %s is not set", where, m.Name, m.APIKeyEnv)
			}
		case m.APIKey != "":
			ep.APIKey = m.APIKey
		}
		if ep.BaseURL == "" {
			return nil, fmt.Errorf("%s (%s): base_url is required (LLM_BASE_URL is not set to inherit)", where, m.Name)
		}
		out = append(out, Model{Name: m.Name, Label: m.Label, Endpoint: ep})
	}
	return out, nil
}

// ModelsPath is where models.json is looked for: MODELS_FILE, else next to persona.md.
func modelsPath(configDir string, getenv func(string) string) string {
	if p := getenv("MODELS_FILE"); p != "" {
		return p
	}
	return filepath.Join(configDir, "models.json")
}
