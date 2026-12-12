package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// maxMCPBody bounds one JSON-RPC request. Uploads go through the UI, so a
// tool call carrying more than this is a mistake or an attack.
const maxMCPBody = 16 << 20

// auth admits a request bearing SECRET_KEY or a token the OAuth flow issued.
func (s *server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if token == "" || !s.tokens.has(token) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="go-brain"`)
			writeJSON(w, http.StatusUnauthorized, errResult{Error: "Unauthorized"})
			return
		}
		next(w, r)
	}
}

type rpcRequest struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      any            `json:"id"`
	Method  string         `json:"method"`
	Params  map[string]any `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      any       `json:"id"`
	Result  any       `json:"result,omitempty"`
	Error   *rpcError `json:"error,omitempty"`
}

type mcpTextContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpToolResult struct {
	Content []mcpTextContent `json:"content"`
	IsError bool             `json:"isError"`
}

type mcpInitializeResult struct {
	ProtocolVersion string          `json:"protocolVersion"`
	ServerInfo      mcpServerInfo   `json:"serverInfo"`
	Capabilities    mcpCapabilities `json:"capabilities"`
	Instructions    string          `json:"instructions,omitempty"`
}

type mcpServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type mcpCapabilities struct {
	Tools struct{} `json:"tools"`
}

func (s *server) handleMCP(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxMCPBody)
	var req rpcRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		status, msg := http.StatusBadRequest, "parse error"
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			status, msg = http.StatusRequestEntityTooLarge, "request too large"
		}
		writeJSON(w, status, rpcResponse{
			JSONRPC: "2.0",
			Error:   &rpcError{Code: -32700, Message: msg},
		})
		return
	}

	// Notifications carry no id and get no JSON-RPC response.
	if req.ID == nil && strings.HasPrefix(req.Method, "notifications/") {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	respond := func(result any) {
		writeJSON(w, http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result})
	}
	respondErr := func(code int, message string) {
		writeJSON(w, http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: code, Message: message}})
	}

	switch req.Method {
	case "initialize":
		respond(mcpInitializeResult{
			ProtocolVersion: "2024-11-05",
			ServerInfo:      mcpServerInfo{Name: "go-brain", Version: version},
			Instructions:    serverInstructions(),
		})
	case "tools/list":
		respond(struct {
			Tools []toolDef `json:"tools"`
		}{Tools: mcpTools})
	case "tools/call":
		name, _ := req.Params["name"].(string)
		args, _ := req.Params["arguments"].(map[string]any)
		result, isError := runTool(s.store, name, args)
		raw, err := json.Marshal(result)
		if err != nil {
			respondErr(-32603, "internal error: "+err.Error())
			return
		}
		respond(mcpToolResult{
			Content: []mcpTextContent{{Type: "text", Text: string(raw)}},
			IsError: isError,
		})
	case "ping":
		respond(struct{}{})
	default:
		respondErr(-32601, "method not found: "+req.Method)
	}
}
