package router

import (
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/svazerID/svazer-router/docs"
)

func readDoc(t *testing.T, name string) string {
	t.Helper()
	raw, err := docs.FS.ReadFile(name)
	if err != nil {
		t.Fatalf("read docs/%s: %v", name, err)
	}
	return string(raw)
}

func TestDocsPageServes(t *testing.T) {
	r := &Router{}
	req := httptest.NewRequest(http.MethodGet, "/docs", nil)
	rec := httptest.NewRecorder()
	r.handleDocs(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /docs = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"Quickstart", "Configuration", "MCP server",
		"API reference", `id="search"`, "Copy", "__NONCE__"} {
		if want == "__NONCE__" {
			if strings.Contains(body, want) {
				t.Error("nonce placeholder leaked into served page")
			}
			continue
		}
		if !strings.Contains(body, want) {
			t.Errorf("docs page missing %q", want)
		}
	}
	if strings.Contains(body, "<script>alert") {
		t.Error("raw script in docs page")
	}
}

// Every internal chapter link and anchor must resolve.
func TestDocsInternalLinksResolve(t *testing.T) {
	chapters := loadChapters()
	if len(chapters) < 10 {
		t.Fatalf("only %d chapters loaded", len(chapters))
	}
	anchors := map[string]bool{}
	for _, ch := range chapters {
		anchors[chapterSlug(ch.file)] = true
		for _, m := range regexp.MustCompile(`id="([^"]+)"`).FindAllStringSubmatch(ch.body, -1) {
			anchors[m[1]] = true
		}
	}
	link := regexp.MustCompile(`\]\(([a-z0-9-]+\.md)(#([a-z0-9-]+))?\)`)
	for _, ch := range chapters {
		src := readDoc(t, ch.file)
		for _, m := range link.FindAllStringSubmatch(src, -1) {
			target := chapterSlug(m[1])
			if m[3] != "" {
				target += "-" + m[3]
			}
			if !anchors[target] {
				t.Errorf("%s links to missing anchor %s", ch.file, target)
			}
		}
	}
}

// Every route registered in router.go must appear in the API reference,
// and every yaml config field must appear in the configuration chapter.
func TestDocsCoverRoutesAndConfigFields(t *testing.T) {
	routerSrc, err := os.ReadFile("router.go")
	if err != nil {
		t.Fatal(err)
	}
	apiRef := readDoc(t, "api-reference.md")
	route := regexp.MustCompile(`HandleFunc\("([A-Z]+) ([^"]+)"`)
	for _, m := range route.FindAllStringSubmatch(string(routerSrc), -1) {
		if m[2] == "/{$}" {
			continue // documented as GET /
		}
		if !strings.Contains(apiRef, "`"+m[1]+" "+m[2]+"`") {
			t.Errorf("route %s %s missing from api-reference.md", m[1], m[2])
		}
	}

	configSrc, err := os.ReadFile("../config/config.go")
	if err != nil {
		t.Fatal(err)
	}
	confDoc := readDoc(t, "configuration.md")
	field := regexp.MustCompile("yaml:\"([a-z_]+)\"")
	seen := map[string]bool{}
	for _, m := range field.FindAllStringSubmatch(string(configSrc), -1) {
		if seen[m[1]] {
			continue
		}
		seen[m[1]] = true
		if !strings.Contains(confDoc, "`"+m[1]+"`") &&
			!strings.Contains(confDoc, "."+m[1]+"`") &&
			!strings.Contains(confDoc, "`"+m[1]+" ") {
			t.Errorf("config field %s missing from configuration.md", m[1])
		}
	}

	mcpSrc, err := os.ReadFile("mcp.go")
	if err != nil {
		t.Fatal(err)
	}
	mcpDoc := readDoc(t, "mcp.md")
	tool := regexp.MustCompile(`Name:\s+"([a-z_]+)"`)
	for _, m := range tool.FindAllStringSubmatch(string(mcpSrc), -1) {
		if !strings.Contains(mcpDoc, "`"+m[1]+"`") {
			t.Errorf("MCP tool %s missing from mcp.md", m[1])
		}
	}
}

// Raw HTML in a chapter is escaped, never executed.
func TestDocsRendererEscapesHTML(t *testing.T) {
	_, body := renderMarkdown("x.md", "# T\n\n<script>alert(1)</script>\n\n[a](javascript:alert(1))\n")
	if strings.Contains(body, "<script>") || strings.Contains(body, "javascript:") {
		t.Fatalf("renderer leaked raw HTML/JS: %s", body)
	}
}
