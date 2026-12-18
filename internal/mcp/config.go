package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Server is one MCP server the user defined: a local command (stdio) or a URL (Streamable HTTP).
type Server struct {
	Name     string
	Command  string
	Args     []string
	Env      map[string]string // added to a minimal environment, see stdio.go
	URL      string
	Headers  map[string]string
	Timeout  time.Duration // cap for one tool call (0: only the engine's PLUGIN_TIMEOUT applies)
	Disabled bool
}

// fileServer is the JSON shape of one server. It accepts the common "mcpServers" layout other MCP clients use.
type fileServer struct {
	Type           string            `json:"type"` // "stdio" | "http" | "streamable-http"; optional, inferred
	Command        string            `json:"command"`
	Args           []string          `json:"args"`
	Env            map[string]string `json:"env"`
	URL            string            `json:"url"`
	Headers        map[string]string `json:"headers"`
	TimeoutSeconds float64           `json:"timeout_seconds"`
	Disabled       bool              `json:"disabled"`
}

var serverNameRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,31}$`)

// Parse reads the contents of an mcp.json:
//
//	{"servers": {"files": {"command": "npx", "args": ["-y", "@modelcontextprotocol/server-filesystem", "/data"]},
//	             "wiki":  {"url": "https://example.com/mcp", "headers": {"Authorization": "Bearer ${WIKI_TOKEN}"}}}}
//
// ("mcpServers" is accepted for "servers".) ${NAME} in args, env, url and headers is replaced by the environment
// variable when a server is started, so secrets need not be written into the file. Unknown fields are an error.
func Parse(data []byte) ([]Server, error) {
	var raw struct {
		Servers    map[string]json.RawMessage `json:"servers"`
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("mcp.json is not valid JSON: %w", err)
	}
	m := raw.Servers
	if m == nil {
		m = raw.MCPServers
	} else if raw.MCPServers != nil {
		return nil, fmt.Errorf(`mcp.json has both "servers" and "mcpServers"`)
	}
	var names []string
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []Server
	for _, n := range names {
		if !serverNameRE.MatchString(n) {
			return nil, fmt.Errorf("mcp.json: server name %q must be 1-32 letters, digits, - or _, starting with a letter", n)
		}
		var fs fileServer
		dec := json.NewDecoder(bytes.NewReader(m[n]))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&fs); err != nil {
			return nil, fmt.Errorf("mcp.json: server %q: %w", n, err)
		}
		s := Server{Name: n, Command: fs.Command, Args: fs.Args, Env: fs.Env, URL: fs.URL, Headers: fs.Headers,
			Timeout: time.Duration(fs.TimeoutSeconds * float64(time.Second)), Disabled: fs.Disabled}
		switch {
		case (s.Command == "") == (s.URL == ""):
			return nil, fmt.Errorf(`mcp.json: server %q needs exactly one of "command" and "url"`, n)
		case fs.Type == "sse":
			return nil, fmt.Errorf(`mcp.json: server %q: the legacy "sse" transport is not supported; use a Streamable HTTP "url"`, n)
		case s.Command != "" && fs.Type != "" && fs.Type != "stdio":
			return nil, fmt.Errorf(`mcp.json: server %q: "command" goes with type "stdio", not %q`, n, fs.Type)
		case s.URL != "" && fs.Type != "" && fs.Type != "http" && fs.Type != "streamable-http":
			return nil, fmt.Errorf(`mcp.json: server %q: "url" goes with type "http", not %q`, n, fs.Type)
		case fs.TimeoutSeconds < 0:
			return nil, fmt.Errorf("mcp.json: server %q: timeout_seconds must not be negative", n)
		}
		out = append(out, s)
	}
	return out, nil
}

// LoadFile reads an mcp.json. A missing file is not an error: it means no MCP servers.
func LoadFile(path string) ([]Server, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

var envRefRE = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expand replaces ${NAME} by the environment variable; a variable that is not set is an error, not an empty string.
func expand(s string, getenv func(string) (string, bool)) (string, error) {
	var missing []string
	out := envRefRE.ReplaceAllStringFunc(s, func(m string) string {
		name := m[2 : len(m)-1]
		v, ok := getenv(name)
		if !ok {
			missing = append(missing, name)
		}
		return v
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("environment variable %s is not set", strings.Join(missing, ", "))
	}
	return out, nil
}
