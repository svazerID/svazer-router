package router

import (
	"html"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/svazerID/svazer-router/docs"
)

// chapterOrder is the reading order of the documentation chapters. A
// chapter file not listed here is appended alphabetically, so adding a
// docs/*.md file never silently drops it from the page.
var chapterOrder = []string{
	"index.md", "quickstart.md", "configuration.md", "combos.md",
	"aliases-and-rename.md", "native-providers.md", "dashboard.md",
	"budgets.md", "alerts.md", "health-probes.md", "embeddings.md",
	"mcp.md", "api-reference.md", "security.md", "troubleshooting.md",
	"faq.md",
}

type docChapter struct {
	file  string
	title string
	body  string // rendered HTML
}

var (
	docsOnce sync.Once
	docsPage string
)

// handleDocs serves the documentation at GET /docs, rendered once from
// the embedded Markdown chapters in docs/.
func (r *Router) handleDocs(w http.ResponseWriter, req *http.Request) {
	docsOnce.Do(func() { docsPage = renderDocsPage(loadChapters()) })
	r.servePage(w, docsPage)
}

func loadChapters() []docChapter {
	entries, err := docs.FS.ReadDir(".")
	if err != nil {
		return nil
	}
	present := map[string]bool{}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".md") {
			present[e.Name()] = true
		}
	}
	var order []string
	for _, name := range chapterOrder {
		if present[name] {
			order = append(order, name)
			delete(present, name)
		}
	}
	var extra []string
	for name := range present {
		extra = append(extra, name)
	}
	sort.Strings(extra)
	order = append(order, extra...)

	chapters := make([]docChapter, 0, len(order))
	for _, name := range order {
		raw, err := docs.FS.ReadFile(name)
		if err != nil {
			continue
		}
		title, body := renderMarkdown(name, string(raw))
		chapters = append(chapters, docChapter{file: name, title: title, body: body})
	}
	return chapters
}

// slug turns heading text into an anchor id.
func slug(text string) string {
	text = strings.ToLower(strings.TrimSpace(text))
	var b strings.Builder
	lastDash := false
	for _, r := range text {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		case !lastDash && b.Len() > 0:
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

// chapterSlug is the anchor prefix for one chapter file.
func chapterSlug(file string) string {
	return slug(strings.TrimSuffix(file, ".md"))
}

var (
	codeSpanRe = regexp.MustCompile("`([^`]+)`")
	linkRe     = regexp.MustCompile(`\[([^\]]+)\]\(([^)\s]+)\)`)
	boldRe     = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	italicRe   = regexp.MustCompile(`\*([^*]+)\*`)
)

// renderInline renders inline Markdown. The text is HTML-escaped first;
// only the renderer's own tags are inserted afterwards, and link targets
// are restricted to http(s), anchors, and chapter files.
func renderInline(text string) string {
	// Protect code spans from further formatting.
	var codes []string
	text = codeSpanRe.ReplaceAllStringFunc(text, func(m string) string {
		inner := codeSpanRe.FindStringSubmatch(m)[1]
		codes = append(codes, "<code>"+html.EscapeString(inner)+"</code>")
		return "\x00" + string(rune(len(codes)-1)) + "\x00"
	})
	text = html.EscapeString(text)
	text = linkRe.ReplaceAllStringFunc(text, func(m string) string {
		parts := linkRe.FindStringSubmatch(m)
		label, target := parts[1], html.UnescapeString(parts[2])
		href := docHref(target)
		if href == "" {
			return label
		}
		return `<a href="` + html.EscapeString(href) + `">` + label + `</a>`
	})
	text = boldRe.ReplaceAllString(text, "<strong>$1</strong>")
	text = italicRe.ReplaceAllString(text, "<em>$1</em>")
	for i, code := range codes {
		text = strings.Replace(text, "\x00"+string(rune(i))+"\x00", code, 1)
	}
	return text
}

// docHref maps a Markdown link target to a page href, or "" to drop it.
// Chapter links (other.md, other.md#heading) become in-page anchors.
func docHref(target string) string {
	if strings.HasPrefix(target, "https://") || strings.HasPrefix(target, "http://") {
		return target
	}
	if strings.HasPrefix(target, "#") {
		return target
	}
	file, anchor, _ := strings.Cut(target, "#")
	if strings.HasSuffix(file, ".md") && !strings.Contains(file, "/") {
		href := "#" + chapterSlug(file)
		if anchor != "" {
			href += "-" + anchor
		}
		return href
	}
	return ""
}

// renderMarkdown renders the Markdown subset the docs use: headings,
// paragraphs, lists, tables, fenced code, blockquotes, rules. It returns
// the chapter title (first H1) and the HTML body. All source text is
// escaped; raw HTML in a chapter is shown as text, never executed.
func renderMarkdown(file, src string) (string, string) {
	prefix := chapterSlug(file)
	title := strings.TrimSuffix(file, ".md")
	var out strings.Builder
	lines := strings.Split(src, "\n")
	i := 0
	flushPara := func(para []string) {
		if len(para) > 0 {
			out.WriteString("<p>" + renderInline(strings.Join(para, " ")) + "</p>\n")
		}
	}
	var para []string
	for i < len(lines) {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
			flushPara(para)
			para = nil
			i++
		case strings.HasPrefix(trimmed, "```"):
			flushPara(para)
			para = nil
			var code []string
			i++
			for i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), "```") {
				code = append(code, lines[i])
				i++
			}
			i++ // closing fence
			out.WriteString(`<div class="codewrap"><div class="codehead"><button class="copy" type="button" aria-label="Copy code"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><rect x="9" y="9" width="12" height="12" rx="2"/><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/></svg><span>Copy</span></button></div><pre><code>` +
				html.EscapeString(strings.Join(code, "\n")) + "</code></pre></div>\n")
		case strings.HasPrefix(trimmed, "#"):
			flushPara(para)
			para = nil
			level := len(trimmed) - len(strings.TrimLeft(trimmed, "#"))
			text := strings.TrimSpace(trimmed[level:])
			if level == 1 {
				title = text
				out.WriteString(`<h1 id="` + prefix + `">` + renderInline(text) + "</h1>\n")
			} else {
				id := prefix + "-" + slug(text)
				tag := "h2"
				if level >= 3 {
					tag = "h3"
				}
				out.WriteString("<" + tag + ` id="` + id + `"><a class="anchor" href="#` + id + `">#</a> ` +
					renderInline(text) + "</" + tag + ">\n")
			}
			i++
		case strings.HasPrefix(trimmed, "|"):
			flushPara(para)
			para = nil
			var rows [][]string
			for i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), "|") {
				row := strings.Trim(strings.TrimSpace(lines[i]), "|")
				var cells []string
				for _, c := range strings.Split(row, "|") {
					cells = append(cells, strings.TrimSpace(c))
				}
				rows = append(rows, cells)
				i++
			}
			out.WriteString(`<div class="tablewrap"><table>`)
			for r, cells := range rows {
				if r == 1 && isTableSeparator(cells) {
					continue
				}
				tag := "td"
				if r == 0 {
					tag = "th"
				}
				out.WriteString("<tr>")
				for _, c := range cells {
					out.WriteString("<" + tag + ">" + renderInline(c) + "</" + tag + ">")
				}
				out.WriteString("</tr>")
			}
			out.WriteString("</table></div>\n")
		case strings.HasPrefix(trimmed, "- ") || isNumberedItem(trimmed):
			flushPara(para)
			para = nil
			ordered := isNumberedItem(trimmed)
			tag := "ul"
			if ordered {
				tag = "ol"
			}
			out.WriteString("<" + tag + ">")
			for i < len(lines) {
				t := strings.TrimSpace(lines[i])
				var item string
				switch {
				case ordered && isNumberedItem(t):
					item = t[strings.Index(t, ".")+1:]
				case !ordered && strings.HasPrefix(t, "- "):
					item = t[2:]
				default:
					goto listDone
				}
				// Continuation lines belong to the item.
				i++
				for i < len(lines) && strings.HasPrefix(lines[i], "  ") &&
					strings.TrimSpace(lines[i]) != "" {
					item += " " + strings.TrimSpace(lines[i])
					i++
				}
				out.WriteString("<li>" + renderInline(strings.TrimSpace(item)) + "</li>")
			}
		listDone:
			out.WriteString("</" + tag + ">\n")
		case trimmed == "---":
			flushPara(para)
			para = nil
			out.WriteString("<hr>\n")
			i++
		case strings.HasPrefix(trimmed, "> "):
			flushPara(para)
			para = nil
			out.WriteString("<blockquote>" + renderInline(trimmed[2:]) + "</blockquote>\n")
			i++
		default:
			para = append(para, trimmed)
			i++
		}
	}
	flushPara(para)
	return title, out.String()
}

func isTableSeparator(cells []string) bool {
	for _, c := range cells {
		if strings.Trim(c, "-: ") != "" {
			return false
		}
	}
	return len(cells) > 0
}

func isNumberedItem(s string) bool {
	dot := strings.Index(s, ". ")
	if dot <= 0 || dot > 3 {
		return false
	}
	for _, r := range s[:dot] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
