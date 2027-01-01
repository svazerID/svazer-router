package router

import (
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"net/http"
	"strings"
)

// The dashboard is a single self-contained page: no CDN, no external
// fonts, no build step. It reads GET /admin/status with the admin key
// the operator types in (kept in localStorage by the page itself).
//
//go:embed dashboard.html
var dashboardHTML string

//go:embed landing.html
var landingHTML string

//go:embed favicon.svg
var faviconSVG []byte

//go:embed og.png
var ogPNG []byte

//go:embed apple-touch-icon.png
var appleTouchPNG []byte

// The operator's real svazer logo (white S bolt + wordmark on black),
// used by the landing page. Embedded as-is, never redrawn.
//
//go:embed logo.jpg
var logoJPG []byte

// handleLogo serves the svazer logo for the landing page.
func (r *Router) handleLogo(w http.ResponseWriter, req *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "image/jpeg")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(logoJPG)
}

// handleFavicon serves the svazer S mark (white on black) for tabs
// and bookmarks. Public and cacheable: it holds no data.
func (r *Router) handleFavicon(w http.ResponseWriter, req *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "image/svg+xml")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(faviconSVG)
}

// handleAppleTouchIcon serves the 180x180 PNG iOS uses for home-screen
// icons (it ignores SVG favicons).
func (r *Router) handleAppleTouchIcon(w http.ResponseWriter, req *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "image/png")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(appleTouchPNG)
}

// handleOGImage serves the 1200x630 social preview card.
func (r *Router) handleOGImage(w http.ResponseWriter, req *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "image/png")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(ogPNG)
}

// handleDashboard serves the dashboard at GET /dashboard. The page itself holds
// no credentials and needs none to load; every data call it makes still
// goes through the admin auth on /admin/status and /admin/reload.
func (r *Router) handleDashboard(w http.ResponseWriter, req *http.Request) {
	r.servePage(w, dashboardHTML)
}

// handleLanding serves the public landing page at GET /. Same
// self-contained rules as the dashboard: embedded, no CDN, strict CSP.
func (r *Router) handleLanding(w http.ResponseWriter, req *http.Request) {
	r.servePage(w, landingHTML)
}

// handleLandingRedirect keeps old /landing links working: the landing
// page now lives at the root.
func (r *Router) handleLandingRedirect(w http.ResponseWriter, req *http.Request) {
	http.Redirect(w, req, "/", http.StatusMovedPermanently)
}

func (r *Router) servePage(w http.ResponseWriter, html string) {
	var nonceBytes [16]byte
	if _, err := rand.Read(nonceBytes[:]); err != nil {
		writeError(w, http.StatusInternalServerError, "internal error", "server_error", "internal_error")
		return
	}
	nonce := base64.RawURLEncoding.EncodeToString(nonceBytes[:])
	page := strings.ReplaceAll(html, "__NONCE__", nonce)

	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	// Strict CSP: the only script/style allowed are this page's own,
	// pinned by the per-request nonce. No unsafe-inline, no external
	// origins, no framing.
	h.Set("Content-Security-Policy",
		"default-src 'none'; "+
			"script-src 'nonce-"+nonce+"'; "+
			"style-src 'nonce-"+nonce+"'; "+
			"connect-src 'self'; "+
			"img-src 'self' data:; "+
			"base-uri 'none'; "+
			"form-action 'self'; "+
			"frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(page))
}
