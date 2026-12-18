// Package engine is mnemo's core: it owns the conversation and runs it. Frontends and plugins only talk to it.
//
//	frontends ──► engine ──► model (any OpenAI-compatible chat/vision/embedding endpoint)
//	(web, Telegram,│  ├────► plugins (HTTP: tools, file handlers, event hooks; no conversation state)
//	 API clients)  │  └────► store (append-only logs: messages, memory events, tool calls)
//	               └─ memory, summaries, scheduling, prompt assembly
//
// One turn (RespondTools) stores the user message, builds the prompt, runs the tool loop and stores the reply. The
// engine, not the model, decides what happened: tool calls are executed and recorded by code (toolrec.go), and what
// the frontends show comes from TurnEvents generated from those facts (stream.go, hub.go).
//
// Files:
//
//	app.go           App, Deps, TurnOpts, Reply and RespondTools, the turn itself
//	tools.go         built-in tools and the tool loop's helpers; plugins.go: HTTP plugin tools and file handlers
//	toolrec.go       the tool-call log and how each turn ended; livetext.go: live preview text of a reply
//	stream.go hub.go TurnEvent and the per-conversation event hub behind GET /v1/stream
//	api*.go          the client API (chat completions, messages, stream, files, memory); outbox.go: files for download
//	providers.go     ToolProvider: the extension point for extra tool sources (MCP is one, outside the engine)
//	maintenance.go   summaries and memory extraction in the background; trigger.go: scheduled turns
//	commands.go      the chat commands (/status, /memory, ...); voice*.go: speech in and out over the API
//
// There is no frontend in the engine: the web page is a static asset served over the client API, and Telegram is the
// separate program cmd/mnemo-telegram (internal/tgbridge), a client of the same API.
//
// Message content is never logged.
package engine
