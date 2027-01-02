package router

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
)

// MCP server: the router as a Model Context Protocol server, so agents
// (Claude Code, Antigravity, Hermes, OpenCode, Cursor, …) can call the
// combo chains and inspect the router as tools.
//
// Implemented on the standard library only — the protocol surface used
// here (initialize, ping, tools/list, tools/call over newline-delimited
// JSON-RPC 2.0 for stdio and single POSTs for streamable HTTP) is small,
// and the project keeps exactly one dependency (YAML). Tool logic is
// transport-independent and reuses the same internal handlers as the
// HTTP API, so fallback, cooldowns, budgets and usage behave identically.
//
// Trust model: stdio is a local process the operator launched with their
// own config, so read/chat tools work without a key; write tools
// (add_provider, add_combo, reload) need the explicit -admin flag.
// HTTP /mcp always needs a Bearer key: a router key gets the read/chat
// tools, the admin key additionally gets the write tools. The one
// exception inside a read tool: test_provider in base_url mode fetches a
// caller-chosen URL server-side, so that mode is admin-only; testing a
// configured provider by name is open to every caller. Provider keys
// never appear in any tool result.

var mcpProtocolVersions = map[string]bool{
	"2024-11-05": true,
	"2025-03-26": true,
	"2025-06-18": true,
	"2025-11-25": true,
}

const mcpLatestProtocol = "2025-06-18"

// mcpCaller is who is on the other end of the transport.
type mcpCaller struct {
	admin     bool
	routerKey string // key chat requests are billed/authorized as
}

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	admin       bool
}

func schema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func prop(typ, desc string) map[string]any {
	return map[string]any{"type": typ, "description": desc}
}

var mcpTools = []mcpTool{
	{
		Name:        "chat",
		Description: "Send a chat completion through the router (combo fallback, cooldowns, key rotation). Returns the answer plus which provider/model served it and how many attempts it took. Costs upstream tokens.",
		InputSchema: schema(map[string]any{
			"model":       prop("string", "Combo name (e.g. combo:utama), model alias, or bare model id from list_models"),
			"messages":    map[string]any{"type": "array", "description": "OpenAI-style messages [{role, content}]", "items": map[string]any{"type": "object"}},
			"temperature": prop("number", "Sampling temperature (optional)"),
			"max_tokens":  prop("integer", "Max completion tokens (optional)"),
		}, "model", "messages"),
	},
	{
		Name:        "list_models",
		Description: "List callable names: combos plus public model names (alias or bare id, never provider/model).",
		InputSchema: schema(map[string]any{}),
	},
	{
		Name:        "status",
		Description: "Router health: per-provider routes, cooldown remaining, consecutive failures, latency, and combos. No keys are ever returned.",
		InputSchema: schema(map[string]any{}),
	},
	{
		Name:        "usage",
		Description: "Persisted usage aggregates: totals, per provider/model/combo, last 24h hourly.",
		InputSchema: schema(map[string]any{}),
	},
	{
		Name:        "test_provider",
		Description: "Check a provider is reachable and list its upstream model ids. Pass name for a configured provider (its stored key is used server-side and never returned). Probing a new base_url + api_key + type is admin-only, since the router fetches that URL server-side.",
		InputSchema: schema(map[string]any{
			"name":     prop("string", "Configured provider name"),
			"base_url": prop("string", "Provider base URL, e.g. https://api.example.com/v1"),
			"api_key":  prop("string", "API key for the probe (only with base_url)"),
			"type":     prop("string", "openai (default), anthropic, or gemini"),
		}),
	},
	{
		Name:        "add_provider",
		Description: "Admin: add a provider to the overlay config (survives restarts, base YAML untouched).",
		admin:       true,
		InputSchema: schema(map[string]any{
			"name":     prop("string", "Unique provider name"),
			"type":     prop("string", "openai (default), anthropic, or gemini"),
			"base_url": prop("string", "Provider base URL"),
			"api_keys": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Provider API keys (rotated automatically)"},
			"models":   map[string]any{"type": "array", "description": "Model ids, or {id, alias, capabilities} objects", "items": map[string]any{}},
		}, "name", "base_url", "models"),
	},
	{
		Name:        "add_combo",
		Description: "Admin: create a combo (virtual model) from an ordered chain of public model names.",
		admin:       true,
		InputSchema: schema(map[string]any{
			"name":     prop("string", "Combo name, e.g. combo:utama"),
			"strategy": prop("string", "priority (default), round_robin, or weighted"),
			"chain":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Ordered public model names (alias or bare id)"},
		}, "name", "chain"),
	},
	{
		Name:        "reload",
		Description: "Admin: reload the config file now (a broken config keeps the previous one).",
		admin:       true,
		InputSchema: schema(map[string]any{}),
	},
}

func mcpResult(id json.RawMessage, result any) []byte {
	out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(idOrNull(id)), "result": result})
	return out
}

func mcpError(id json.RawMessage, code int, message string) []byte {
	out, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": json.RawMessage(idOrNull(id)),
		"error": map[string]any{"code": code, "message": message},
	})
	return out
}

func idOrNull(id json.RawMessage) []byte {
	if len(id) == 0 {
		return []byte("null")
	}
	return id
}

// handleMCPMessage processes one JSON-RPC message. It returns nil for
// notifications (no response is sent).
func (r *Router) handleMCPMessage(ctx context.Context, raw []byte, caller mcpCaller) []byte {
	var req mcpRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return mcpError(nil, -32700, "parse error")
	}
	isNotification := len(req.ID) == 0
	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &params)
		version := params.ProtocolVersion
		if !mcpProtocolVersions[version] {
			version = mcpLatestProtocol
		}
		return mcpResult(req.ID, map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "svazer-router", "version": r.version},
			"instructions":    "Chat through combo chains with the chat tool; list_models shows callable names; status/usage inspect the router.",
		})
	case "ping":
		return mcpResult(req.ID, map[string]any{})
	case "tools/list":
		tools := []mcpTool{}
		for _, tool := range mcpTools {
			if tool.admin && !caller.admin {
				continue
			}
			tools = append(tools, tool)
		}
		return mcpResult(req.ID, map[string]any{"tools": tools})
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Name == "" {
			return mcpError(req.ID, -32602, "invalid params: name is required")
		}
		var tool *mcpTool
		for i := range mcpTools {
			if mcpTools[i].Name == params.Name {
				tool = &mcpTools[i]
			}
		}
		if tool == nil {
			return mcpError(req.ID, -32602, "unknown tool: "+params.Name)
		}
		if tool.admin && !caller.admin {
			return mcpResult(req.ID, toolErrorResult("tool "+params.Name+" requires admin access (stdio: start with -admin; HTTP: use the admin key)"))
		}
		args := params.Arguments
		if len(args) == 0 {
			args = []byte("{}")
		}
		text, isErr := r.callMCPTool(ctx, params.Name, args, caller)
		return mcpResult(req.ID, map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}},
			"isError": isErr,
		})
	default:
		if isNotification {
			return nil
		}
		return mcpError(req.ID, -32601, "method not found: "+req.Method)
	}
}

func toolErrorResult(message string) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": message}},
		"isError": true,
	}
}

// invoke runs one internal HTTP handler and returns status + body. The
// synthesized request carries only the auth the caller is entitled to.
func (r *Router) invoke(ctx context.Context, handler http.HandlerFunc, method, path string, body []byte, bearer string) (int, http.Header, []byte) {
	req := httptest.NewRequest(method, path, bytes.NewReader(body)).WithContext(ctx)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec.Code, rec.Header(), rec.Body.Bytes()
}

func errorText(status int, body []byte) string {
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Error.Message != "" {
		return parsed.Error.Message
	}
	return fmt.Sprintf("request failed with HTTP %d", status)
}

// callMCPTool executes one tool, returning the text result and whether it
// is an error the model should see (MCP isError), never a stack trace.
func (r *Router) callMCPTool(ctx context.Context, name string, args json.RawMessage, caller mcpCaller) (string, bool) {
	cfg := r.cfg.Load()
	adminKey := cfg.Auth.AdminKey
	switch name {
	case "chat":
		var in struct {
			Model       string          `json:"model"`
			Messages    json.RawMessage `json:"messages"`
			Temperature *float64        `json:"temperature"`
			MaxTokens   *int            `json:"max_tokens"`
		}
		if err := json.Unmarshal(args, &in); err != nil || in.Model == "" || len(in.Messages) == 0 {
			return "chat requires model and messages", true
		}
		body := map[string]any{"model": in.Model, "messages": json.RawMessage(in.Messages), "stream": false}
		if in.Temperature != nil {
			body["temperature"] = *in.Temperature
		}
		if in.MaxTokens != nil {
			body["max_tokens"] = *in.MaxTokens
		}
		raw, _ := json.Marshal(body)
		status, header, respBody := r.invoke(ctx, r.handleChat, http.MethodPost, "/v1/chat/completions", raw, caller.routerKey)
		if status < 200 || status >= 300 {
			return errorText(status, respBody), true
		}
		var parsed struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
			Usage json.RawMessage `json:"usage"`
		}
		_ = json.Unmarshal(respBody, &parsed)
		content := ""
		if len(parsed.Choices) > 0 {
			content = parsed.Choices[0].Message.Content
		}
		attempts := 0
		fmt.Sscan(header.Get("X-Router-Attempts"), &attempts)
		out, _ := json.Marshal(map[string]any{
			"content":  content,
			"provider": header.Get("X-Router-Provider"),
			"model":    header.Get("X-Router-Model"),
			"attempts": attempts,
			"tokens":   usageTokens(parsed.Usage),
		})
		return string(out), false
	case "list_models":
		status, _, body := r.invoke(ctx, r.handleModels, http.MethodGet, "/v1/models", nil, caller.routerKey)
		if status != http.StatusOK {
			return errorText(status, body), true
		}
		return string(body), false
	case "status":
		status, _, body := r.invoke(ctx, r.handleAdminStatus, http.MethodGet, "/admin/status", nil, adminKey)
		if status != http.StatusOK {
			return errorText(status, body), true
		}
		// Drop the request log: agents need health, not history, and it
		// keeps the result small.
		var parsed map[string]any
		if json.Unmarshal(body, &parsed) == nil {
			delete(parsed, "recent_requests")
			out, _ := json.Marshal(parsed)
			return string(out), false
		}
		return string(body), false
	case "usage":
		status, _, body := r.invoke(ctx, r.handleAdminUsage, http.MethodGet, "/admin/usage", nil, adminKey)
		if status != http.StatusOK {
			return errorText(status, body), true
		}
		return string(body), false
	case "test_provider":
		var in struct {
			Name    string `json:"name"`
			BaseURL string `json:"base_url"`
			APIKey  string `json:"api_key"`
			Type    string `json:"type"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "invalid arguments", true
		}
		if in.Name == "" && !caller.admin {
			// base_url mode fetches a caller-chosen URL from the router
			// (SSRF-shaped); name mode only touches configured providers.
			return "test_provider with base_url requires admin access (stdio: start with -admin; HTTP: use the admin key); router keys may test a configured provider by name", true
		}
		if in.Name != "" {
			p := cfg.ProviderByName(in.Name)
			if p == nil {
				return fmt.Sprintf("provider %q not found", in.Name), true
			}
			in.BaseURL, in.Type = p.BaseURL, p.Type
			in.APIKey = ""
			for _, k := range p.APIKeys {
				if k != "" {
					in.APIKey = k
					break
				}
			}
		}
		if in.BaseURL == "" {
			return "test_provider requires name or base_url", true
		}
		raw, _ := json.Marshal(map[string]any{"base_url": in.BaseURL, "api_key": in.APIKey, "type": in.Type})
		status, _, body := r.invoke(ctx, r.handleAdminProviderTest, http.MethodPost, "/admin/providers/test", raw, adminKey)
		if status != http.StatusOK {
			return errorText(status, body), true
		}
		return string(body), false
	case "add_provider":
		status, _, body := r.invoke(ctx, r.handleAdminProviderCreate, http.MethodPost, "/admin/providers", args, adminKey)
		if status != http.StatusCreated {
			return errorText(status, body), true
		}
		return string(body), false
	case "add_combo":
		var in struct {
			Name     string   `json:"name"`
			Strategy string   `json:"strategy"`
			Chain    []string `json:"chain"`
		}
		if err := json.Unmarshal(args, &in); err != nil || in.Name == "" || len(in.Chain) == 0 {
			return "add_combo requires name and a non-empty chain", true
		}
		if in.Strategy == "" {
			in.Strategy = "priority"
		}
		chain := make([]map[string]any, len(in.Chain))
		for i, route := range in.Chain {
			chain[i] = map[string]any{"route": route}
		}
		raw, _ := json.Marshal(map[string]any{"name": in.Name, "strategy": in.Strategy, "chain": chain})
		status, _, body := r.invoke(ctx, r.handleAdminComboCreate, http.MethodPost, "/admin/combos", raw, adminKey)
		if status != http.StatusCreated && status != http.StatusOK {
			return errorText(status, body), true
		}
		return string(body), false
	case "reload":
		status, _, body := r.invoke(ctx, r.handleAdminReload, http.MethodPost, "/admin/reload", nil, adminKey)
		if status != http.StatusOK {
			return errorText(status, body), true
		}
		return string(body), false
	}
	return "unknown tool: " + name, true
}

// ServeMCPStdio runs the MCP stdio transport: newline-delimited JSON-RPC
// on in/out. Nothing but protocol messages is written to out; the caller
// keeps logs on stderr. Chat is authorized/billed as the first configured
// router key (the operator launched this process with their own config).
func (r *Router) ServeMCPStdio(ctx context.Context, in io.Reader, out io.Writer, admin bool) error {
	cfg := r.cfg.Load()
	caller := mcpCaller{admin: admin}
	if len(cfg.Auth.RouterKeys) > 0 {
		caller.routerKey = cfg.Auth.RouterKeys[0]
	}
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64<<10), 16<<20)
	writer := bufio.NewWriter(out)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		if resp := r.handleMCPMessage(ctx, line, caller); resp != nil {
			if _, err := writer.Write(append(resp, '\n')); err != nil {
				return err
			}
			if err := writer.Flush(); err != nil {
				return err
			}
		}
	}
	return scanner.Err()
}

// handleMCPHTTP serves the streamable-HTTP transport at POST /mcp:
// one JSON-RPC message per POST, JSON response (202 for notifications).
// A Bearer router key is required; the admin key unlocks write tools.
func (r *Router) handleMCPHTTP(w http.ResponseWriter, req *http.Request) {
	cfg := r.cfg.Load()
	// DNS-rebinding guard: browsers send Origin; non-browser MCP clients
	// usually do not. A cross-origin browser POST is never legitimate here.
	if origin := req.Header.Get("Origin"); origin != "" {
		host := strings.TrimPrefix(strings.TrimPrefix(origin, "https://"), "http://")
		if host != req.Host {
			writeError(w, http.StatusForbidden, "cross-origin MCP requests are not allowed", "invalid_request_error", "forbidden_origin")
			return
		}
	}
	token := bearerToken(req)
	caller := mcpCaller{}
	switch {
	case cfg.Auth.AdminKey != "" && keyMatches(token, []string{cfg.Auth.AdminKey}):
		caller.admin = true
		if len(cfg.Auth.RouterKeys) > 0 {
			caller.routerKey = cfg.Auth.RouterKeys[0]
		}
	case keyMatches(token, cfg.Auth.RouterKeys):
		caller.routerKey = token
	case len(cfg.Auth.RouterKeys) == 0 && cfg.Auth.AllowNoAuth:
		// Explicitly open config: same posture as the rest of the API.
	default:
		writeError(w, http.StatusUnauthorized, "invalid or missing API key", "invalid_request_error", "invalid_api_key")
		return
	}
	maxBody := int64(cfg.Server.MaxBodyMB) << 20
	if maxBody <= 0 {
		maxBody = 10 << 20
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, maxBody+1))
	if err != nil || int64(len(body)) > maxBody {
		writeError(w, http.StatusBadRequest, "could not read request body", "invalid_request_error", "bad_request")
		return
	}
	resp := r.handleMCPMessage(req.Context(), bytes.TrimSpace(body), caller)
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(resp)
}
