package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// Protocol versions this client speaks, newest first.
var protocolVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("MCP error %d: %s", e.Code, e.Message) }

func (m *rpcMsg) isRequest() bool  { return m.Method != "" && len(m.ID) > 0 }
func (m *rpcMsg) isResponse() bool { return m.Method == "" && len(m.ID) > 0 }

// replyTo answers a request the server made: ping gets an empty result, everything else "method not found" (the client
// declares no capabilities that would let a server ask for more).
func replyTo(req *rpcMsg) rpcMsg {
	r := rpcMsg{JSONRPC: "2.0", ID: req.ID}
	if req.Method == "ping" {
		r.Result = json.RawMessage(`{}`)
	} else {
		r.Error = &rpcError{Code: -32601, Message: "method not supported by this client: " + req.Method}
	}
	return r
}

// errSessionExpired means the server forgot our session (HTTP 404): nothing was executed, reconnecting and trying
// again is safe.
var errSessionExpired = errors.New("MCP session expired")

// transport moves JSON-RPC messages to one server. Implementations are safe for concurrent use.
type transport interface {
	call(ctx context.Context, method string, params any) (json.RawMessage, error)
	notify(ctx context.Context, method string, params any) error
	alive() bool
	close()
}
