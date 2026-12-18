package main

// MCP is an optional part: this file is the only place that knows about it. Delete this file and internal/mcp and
// mnemo builds and runs without MCP, with nothing else to change.

import (
	"log/slog"
	"os"
	"path/filepath"

	"mnemo/internal/config"
	"mnemo/internal/engine"
	"mnemo/internal/mcp"
)

func init() {
	providerSources = append(providerSources, func(cfg *config.Config) ([]engine.ToolProvider, func(), error) {
		path := os.Getenv("MCP_FILE")
		if path == "" {
			path = filepath.Join(cfg.ConfigDir, "mcp.json")
		}
		servers, err := mcp.LoadFile(path)
		if err != nil {
			return nil, nil, err
		}
		ps := mcp.Providers(servers)
		if len(ps) > 0 {
			slog.Info("MCP servers configured", "file", path, "servers", len(ps))
		}
		closeAll := func() {
			for _, p := range ps {
				if c, ok := p.(interface{ Close() error }); ok {
					c.Close()
				}
			}
		}
		return ps, closeAll, nil
	})
}
