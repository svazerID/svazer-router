package router

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/svazerID/svazer-router/internal/config"
)

func mcpTestRouter(t *testing.T) (*Router, *httptest.Server) {
	t.Helper()
	var hits atomic.Int32
	upstream := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
			return
		}
		okHandler(&hits, "halo dari upstream")(w, r)
	})
	cfg := makeConfig(t,
		[]config.Provider{provider("alpha", upstream.URL, []string{"alpha-secret-key"})},
		map[string]config.Combo{"combo:utama": {Strategy: "priority", Chain: chain("m-alpha")}},
	)
	return newTestRouter(cfg), upstream
}

func rpc(t *testing.T, r *Router, admin bool, line string) map[string]any {
	t.Helper()
	resp := r.handleMCPMessage(context.Background(), []byte(line), mcpCaller{admin: admin, routerKey: testRouterKey})
	if resp == nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(resp, &out); err != nil {
		t.Fatalf("bad rpc response %s: %v", resp, err)
	}
	return out
}

func toolText(t *testing.T, resp map[string]any) string {
	t.Helper()
	result, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result in %v", resp)
	}
	content, ok := result["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("no content in %v", result)
	}
	text, _ := content[0].(map[string]any)["text"].(string)
	return text
}

func TestMCPInitializeAndToolsList(t *testing.T) {
	r, _ := mcpTestRouter(t)
	resp := rpc(t, r, false, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	result := resp["result"].(map[string]any)
	if result["protocolVersion"] != "2025-03-26" {
		t.Fatalf("protocolVersion = %v", result["protocolVersion"])
	}
	serverInfo := result["serverInfo"].(map[string]any)
	if serverInfo["name"] != "svazer-router" {
		t.Fatalf("serverInfo = %v", serverInfo)
	}
	if got := rpc(t, r, false, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); got != nil {
		t.Fatalf("notification answered: %v", got)
	}
	resp = rpc(t, r, false, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	tools := resp["result"].(map[string]any)["tools"].([]any)
	names := map[string]bool{}
	for _, tool := range tools {
		m := tool.(map[string]any)
		names[m["name"].(string)] = true
		if _, ok := m["inputSchema"].(map[string]any); !ok {
			t.Fatalf("tool %v missing inputSchema", m["name"])
		}
	}
	for _, want := range []string{"chat", "list_models", "status", "usage", "test_provider"} {
		if !names[want] {
			t.Errorf("missing tool %s in %v", want, names)
		}
	}
	for _, adminOnly := range []string{"add_provider", "add_combo", "reload"} {
		if names[adminOnly] {
			t.Errorf("admin tool %s listed without admin", adminOnly)
		}
	}
	resp = rpc(t, r, true, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	tools = resp["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 8 {
		t.Fatalf("admin tools = %d, want 8", len(tools))
	}
	resp = rpc(t, r, false, `{"jsonrpc":"2.0","id":4,"method":"ping"}`)
	if _, ok := resp["result"]; !ok {
		t.Fatalf("ping = %v", resp)
	}
	resp = rpc(t, r, false, `{"jsonrpc":"2.0","id":5,"method":"nope"}`)
	if resp["error"].(map[string]any)["code"].(float64) != -32601 {
		t.Fatalf("unknown method = %v", resp)
	}
}

func TestMCPToolsCall(t *testing.T) {
	r, _ := mcpTestRouter(t)
	call := func(id int, name, args string) map[string]any {
		return rpc(t, r, false, `{"jsonrpc":"2.0","id":`+itoa(id)+`,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
	}
	text := toolText(t, call(1, "chat", `{"model":"combo:utama","messages":[{"role":"user","content":"hi"}]}`))
	for _, want := range []string{"halo dari upstream", `"provider":"alpha"`, `"attempts":1`} {
		if !strings.Contains(text, want) {
			t.Errorf("chat result missing %s: %s", want, text)
		}
	}
	text = toolText(t, call(2, "list_models", `{}`))
	if !strings.Contains(text, "combo:utama") || !strings.Contains(text, "m-alpha") {
		t.Errorf("list_models = %s", text)
	}
	text = toolText(t, call(3, "status", `{}`))
	if !strings.Contains(text, `"name":"alpha"`) || strings.Contains(text, "alpha-secret-key") {
		t.Errorf("status = %s", text)
	}
	text = toolText(t, call(4, "usage", `{}`))
	if !strings.Contains(text, "alpha") {
		t.Errorf("usage = %s", text)
	}
	text = toolText(t, call(5, "test_provider", `{"name":"alpha"}`))
	if !strings.Contains(text, `"m"`) || strings.Contains(text, "alpha-secret-key") {
		t.Errorf("test_provider = %s", text)
	}
	// Admin tool without admin: tool error, not success.
	resp := call(6, "reload", `{}`)
	if resp["result"].(map[string]any)["isError"] != true {
		t.Fatalf("reload without admin = %v", resp)
	}
	// Unknown tool: JSON-RPC error.
	resp = call(7, "nope", `{}`)
	if _, ok := resp["error"]; !ok {
		t.Fatalf("unknown tool = %v", resp)
	}
}

// Probing an arbitrary base_url makes the router fetch a caller-chosen
// URL server-side, so only admin callers may do it. Router-key callers
// may still test a configured provider by name.
func TestMCPTestProviderBaseURLAdminOnly(t *testing.T) {
	var modelHits atomic.Int32
	upstream := mockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			modelHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
			return
		}
		http.NotFound(w, r)
	})
	cfg := makeConfig(t,
		[]config.Provider{provider("alpha", upstream.URL, []string{"alpha-secret-key"})},
		map[string]config.Combo{"combo:utama": {Strategy: "priority", Chain: chain("m-alpha")}},
	)
	r := newTestRouter(cfg)
	call := func(admin bool, args string) map[string]any {
		return rpc(t, r, admin, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"test_provider","arguments":`+args+`}}`)
	}

	// Router key + base_url: rejected clearly, upstream never fetched.
	resp := call(false, `{"base_url":"`+upstream.URL+`/v1","api_key":"whatever"}`)
	if resp["result"].(map[string]any)["isError"] != true {
		t.Fatalf("router-key base_url probe not rejected: %v", resp)
	}
	if text := toolText(t, resp); !strings.Contains(text, "admin") {
		t.Errorf("rejection should name admin requirement: %s", text)
	}
	if got := modelHits.Load(); got != 0 {
		t.Fatalf("rejected probe still fetched upstream %d time(s)", got)
	}

	// Router key + name: still allowed for everyone.
	text := toolText(t, call(false, `{"name":"alpha"}`))
	if !strings.Contains(text, `"m"`) {
		t.Errorf("router-key name probe = %s", text)
	}

	// Admin + base_url: allowed.
	text = toolText(t, call(true, `{"base_url":"`+upstream.URL+`/v1","api_key":"whatever"}`))
	if !strings.Contains(text, `"m"`) {
		t.Errorf("admin base_url probe = %s", text)
	}
}

func itoa(i int) string {
	return string(rune('0' + i))
}

func TestMCPStdio(t *testing.T) {
	r, _ := mcpTestRouter(t)
	in := strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}` + "\n" +
			`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" +
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_models","arguments":{}}}` + "\n")
	var out strings.Builder
	if err := r.ServeMCPStdio(context.Background(), in, &out, false); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(strings.NewReader(out.String()))
	lines := 0
	for scanner.Scan() {
		var msg map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			t.Fatalf("stdout not pure JSON-RPC: %q", scanner.Text())
		}
		lines++
	}
	if lines != 2 {
		t.Fatalf("stdio lines = %d, want 2: %q", lines, out.String())
	}
}

func TestMCPHTTPAuth(t *testing.T) {
	r, _ := mcpTestRouter(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	if rec := request(t, r, http.MethodPost, "/mcp", body, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no key = %d %s", rec.Code, rec.Body)
	}
	if rec := request(t, r, http.MethodPost, "/mcp", body, "wrong"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong key = %d", rec.Code)
	}
	rec := request(t, r, http.MethodPost, "/mcp", body, testRouterKey)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "add_provider") {
		t.Fatalf("router key = %d %s", rec.Code, rec.Body)
	}
	rec = request(t, r, http.MethodPost, "/mcp", body, testAdminKey)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "add_provider") {
		t.Fatalf("admin key = %d %s", rec.Code, rec.Body)
	}
	// Notification over HTTP: 202, empty body.
	rec = request(t, r, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, testRouterKey)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("notification = %d %s", rec.Code, rec.Body)
	}
	if rec := request(t, r, http.MethodGet, "/mcp", "", testRouterKey); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp = %d", rec.Code)
	}
}

func TestMCPAdminTools(t *testing.T) {
	var hits atomic.Int32
	alpha := mockProvider(t, okHandler(&hits, "ok"))
	r, _ := adminRouter(t, alpha.URL, alpha.URL)
	call := func(name, args string) map[string]any {
		return rpc(t, r, true, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
	}
	text := toolText(t, call("add_provider", `{"name":"gamma","base_url":"`+alpha.URL+`/v1","api_keys":["gamma-secret-key-7777"],"models":["g1"]}`))
	if strings.Contains(text, "gamma-secret-key-7777") || !strings.Contains(text, `"name":"gamma"`) {
		t.Fatalf("add_provider = %s", text)
	}
	text = toolText(t, call("add_combo", `{"name":"combo:baru","chain":["g1","m1"]}`))
	if !strings.Contains(text, "combo:baru") {
		t.Fatalf("add_combo = %s", text)
	}
	text = toolText(t, call("reload", `{}`))
	if !strings.Contains(text, "reloaded") {
		t.Fatalf("reload = %s", text)
	}
}
