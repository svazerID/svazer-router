package router

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/svazerID/svazer-router/internal/config"
)

func dashboardRouter(t *testing.T) *Router {
	t.Helper()
	cfg := makeConfig(t,
		[]config.Provider{provider("p1", "http://127.0.0.1:9", []string{"k1"})},
		map[string]config.Combo{"combo:utama": {Strategy: "priority", Chain: chain("p1/m")}},
	)
	return New(cfg, "", "test", nil)
}

func TestDashboardServedAtDashboard(t *testing.T) {
	r := dashboardRouter(t)
	rec := request(t, r, "GET", "/dashboard", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /dashboard = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q, want text/html", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Svazer Router") {
		t.Error("dashboard HTML missing title/wordmark")
	}
	// The page must never embed credentials.
	for _, secret := range []string{testAdminKey, testRouterKey} {
		if strings.Contains(body, secret) {
			t.Errorf("dashboard HTML leaks %q", secret)
		}
	}
}

func TestDashboardSecurityHeaders(t *testing.T) {
	r := dashboardRouter(t)
	rec := request(t, r, "GET", "/dashboard", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /dashboard = %d, want 200", rec.Code)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if csp == "" {
		t.Fatal("missing Content-Security-Policy")
	}
	if strings.Contains(csp, "unsafe-inline") || strings.Contains(csp, "unsafe-eval") {
		t.Errorf("CSP must not allow unsafe-inline/eval: %s", csp)
	}
	for _, want := range []string{"default-src 'none'", "connect-src 'self'", "frame-ancestors 'none'", "base-uri 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP missing %q: %s", want, csp)
		}
	}
	// The nonce in the CSP must match the inline script/style tags,
	// otherwise the browser would block the dashboard's own code.
	m := regexp.MustCompile(`script-src 'nonce-([A-Za-z0-9+/=_-]+)'`).FindStringSubmatch(csp)
	if m == nil {
		t.Fatalf("CSP has no script nonce: %s", csp)
	}
	nonce := m[1]
	body := rec.Body.String()
	if !strings.Contains(body, `<script nonce="`+nonce+`"`) {
		t.Error("script tag nonce does not match CSP nonce")
	}
	if !strings.Contains(body, `<style nonce="`+nonce+`"`) {
		t.Error("style tag nonce does not match CSP nonce")
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("Referrer-Policy = %q, want no-referrer", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	// A fresh nonce per request.
	rec2 := request(t, r, "GET", "/dashboard", "", "")
	if rec2.Header().Get("Content-Security-Policy") == csp {
		t.Error("CSP nonce identical across requests; want per-request nonce")
	}
}

func TestDashboardDoesNotShadowAPI(t *testing.T) {
	r := dashboardRouter(t)
	if rec := request(t, r, "GET", "/health", "", ""); rec.Code != http.StatusOK {
		t.Errorf("GET /health = %d, want 200", rec.Code)
	}
	rec := request(t, r, "GET", "/tidak-ada", "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /tidak-ada = %d, want 404", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("unknown path Content-Type = %q, want JSON 404", ct)
	}
	if rec := request(t, r, "POST", "/", "", ""); rec.Code == http.StatusOK {
		t.Error("POST / must not serve a page")
	}
}

func TestDashboardHasNoNativeSelectOrDialog(t *testing.T) {
	r := dashboardRouter(t)
	body := request(t, r, "GET", "/dashboard", "", "").Body.String()
	// Native browser UI is banned: dialogs and the Android select sheet.
	for _, banned := range []string{"<select", "window.confirm", "window.alert",
		"window.prompt", "<dialog", "text-stroke", "big-link", "innerHTML"} {
		if strings.Contains(body, banned) {
			t.Errorf("dashboard contains banned native UI %q", banned)
		}
	}
	if !strings.Contains(body, "makeDropdown") {
		t.Error("dashboard missing custom dropdown")
	}
	// Modal/dropdown touch scroll (phone video 2027-01-02): the panel's own
	// scroll must not close it, options are opaque one-line ellipsis, the
	// modal body scrolls while the footer stays put.
	for _, want := range []string{"modal-body", "overscroll-behavior:contain",
		"-webkit-overflow-scrolling:touch", "touch-action:pan-y",
		".dd-opt>span:last-child", "text-overflow:ellipsis",
		`classList.contains("dd-panel")`} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard missing touch-scroll fix %q", want)
		}
	}
	// Camouflage actions are banned: Send must be a real primary button,
	// not underlined text blending into the background.
	if !strings.Contains(body, `class="btn primary pg-send" id="pg-send"`) {
		t.Error("playground Send is not a primary button")
	}
	// Assistant answers render markdown via DOM textContent only (model
	// output is untrusted; innerHTML is banned above).
	for _, want := range []string{"renderMarkdown", "mdInline", "md-code", "md-copy",
		"md-table-wrap", "noopener"} {
		if !strings.Contains(body, want) {
			t.Errorf("playground markdown missing %q", want)
		}
	}
	for _, want := range []string{"chat-thread", "composer-box", "pgHistory", "pg-new", "typing"} {
		if !strings.Contains(body, want) {
			t.Errorf("playground chat missing %q", want)
		}
	}
}

func TestFaviconAndOGImage(t *testing.T) {
	r := dashboardRouter(t)
	rec := request(t, r, "GET", "/favicon.svg", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /favicon.svg = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/svg+xml" {
		t.Errorf("favicon Content-Type = %q, want image/svg+xml", ct)
	}
	if !strings.Contains(rec.Body.String(), "<svg") {
		t.Error("favicon body is not SVG")
	}
	rec = request(t, r, "GET", "/og.png", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /og.png = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
		t.Errorf("og Content-Type = %q, want image/png", ct)
	}
	if !strings.HasPrefix(rec.Body.String(), "\x89PNG") {
		t.Error("og body is not PNG")
	}
	// Head links the assets and carries OG/Twitter meta.
	body := request(t, r, "GET", "/dashboard", "", "").Body.String()
	for _, want := range []string{`rel="icon" href="/favicon.svg"`, `property="og:image" content="/og.png"`, `name="twitter:card" content="summary_large_image"`, `name="theme-color" content="#000000"`} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard head missing %q", want)
		}
	}
}

func TestLandingPage(t *testing.T) {
	r := dashboardRouter(t)
	rec := request(t, r, "GET", "/", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"One endpoint.", "Open dashboard",
		"https://github.com/svazerID/svazer-router",
		`property="og:image"`, `rel="icon"`, `id="graph"`,
		"combo:utama", `src="/logo.jpg"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("landing missing %q", want)
		}
	}
	if strings.Contains(body, "__NONCE__") {
		t.Error("landing nonce placeholder not replaced")
	}
	for _, banned := range []string{"window.confirm", "window.alert", "window.prompt", "cdn.", "googleapis", "text-stroke", "color:transparent"} {
		if strings.Contains(body, banned) {
			t.Errorf("landing contains banned %q", banned)
		}
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "unsafe-inline") {
		t.Errorf("landing CSP = %q", csp)
	}
}

func TestLogoRoute(t *testing.T) {
	r := dashboardRouter(t)
	rec := request(t, r, "GET", "/logo.jpg", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /logo.jpg = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Errorf("logo content-type = %q", ct)
	}
	body := rec.Body.Bytes()
	if len(body) < 1000 || body[0] != 0xff || body[1] != 0xd8 {
		t.Errorf("logo body is not a JPEG (%d bytes)", len(body))
	}
}

func TestLandingRedirectsToRoot(t *testing.T) {
	r := dashboardRouter(t)
	rec := request(t, r, "GET", "/landing", "", "")
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("GET /landing = %d, want 301", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Errorf("Location = %q, want /", loc)
	}
}

func TestDashboardLoginPermanentAndClear(t *testing.T) {
	r := dashboardRouter(t)
	rec := request(t, r, "GET", "/dashboard", "", "")
	body := rec.Body.String()
	for _, want := range []string{
		"localStorage.getItem(KEY_NAME)", "localStorage.setItem(KEY_NAME",
		"localStorage.removeItem(KEY_NAME)", `id="login-btn"`,
		">Log in</span>", "Saved in this browser until you log out",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard login missing %q", want)
		}
	}
	login := body[:strings.Index(body, `id="app-view"`)]
	if strings.Contains(login, ">Landing</a>") {
		t.Error("login view must not link back to the landing page")
	}
	if strings.Contains(body, "sessionStorage.setItem") {
		t.Error("admin key must persist in localStorage, not sessionStorage")
	}
}
