// Package mcp is an optional Model Context Protocol client: it turns MCP servers (local programs over stdio, or remote
// ones over Streamable HTTP) into tools for the model. It plugs into the engine through engine.ToolProvider and is
// wired in at exactly one place, cmd/mnemo/mcp.go. The engine never imports it (a test enforces that), so a fork that
// does not want MCP deletes this directory and that one file, and nothing else changes.
//
// What is supported: the tools part of the protocol (initialize, tools/list with paging, tools/call), text, image,
// audio and embedded-resource results, structured results, and pings from the server. Not supported: the legacy
// HTTP+SSE transport (2024-11-05), server-initiated sampling, roots and elicitation (the client does not declare those
// capabilities, so a conforming server does not send them), prompts and resources as such.
//
// Servers are defined by the user in mcp.json (see LoadFile); nothing is built in.
package mcp
