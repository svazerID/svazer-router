package router

import (
	"html"
	"strings"
)

// renderDocsPage builds the single-page documentation: sidebar chapters
// on desktop, a drawer on mobile, client-side search filtering chapters,
// and copy buttons on code blocks. Black-and-white, same identity as the
// landing and dashboard; the __NONCE__ placeholder is pinned by
// servePage's CSP like every other page.
func renderDocsPage(chapters []docChapter) string {
	var nav, body strings.Builder
	for _, ch := range chapters {
		nav.WriteString(`<a class="navlink" href="#` + chapterSlug(ch.file) + `">` +
			html.EscapeString(ch.title) + "</a>\n")
		body.WriteString(`<section class="chapter" data-title="` +
			html.EscapeString(strings.ToLower(ch.title)) + `">` + ch.body + "</section>\n")
	}
	return strings.NewReplacer("__NAV__", nav.String(), "__BODY__", body.String()).
		Replace(docsHTML)
}

const docsHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Documentation — Svazer Router</title>
<meta name="description" content="Svazer Router documentation: quickstart, configuration, combos, dashboard, MCP, API reference.">
<meta name="theme-color" content="#000000">
<link rel="icon" href="/favicon.svg" type="image/svg+xml">
<link rel="apple-touch-icon" href="/apple-touch-icon.png">
<style nonce="__NONCE__">
*{box-sizing:border-box}
:root{--bg:#000;--panel:#101010;--edge:#737373;--line:#262626;--text:#f5f5f5;--muted:#a3a3a3;--faint:#737373}
body{margin:0;background:var(--bg);color:var(--text);font:16px/1.65 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif}
a{color:var(--text);text-decoration:underline;text-underline-offset:3px}
code{font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:.88em;background:var(--panel);border:1px solid var(--line);padding:1px 5px;}
header{position:sticky;top:0;z-index:50;display:flex;align-items:center;gap:14px;padding:12px 20px;background:#000;border-bottom:1px solid var(--line)}
header img{width:30px;height:30px;object-fit:cover;mix-blend-mode:screen}
.brand{font-weight:800;letter-spacing:.02em;text-decoration:none}
.brand .slash{color:var(--faint);font-weight:400}
header nav{margin-left:auto;display:flex;gap:18px}
header nav a{text-decoration:none;color:var(--muted);font-size:14px}
header nav a:hover{color:var(--text)}
#menu-btn{display:none;background:var(--panel);color:var(--text);border:1px solid var(--edge);min-height:44px;padding:0 16px;font:inherit;cursor:pointer}
.layout{display:grid;grid-template-columns:264px minmax(0,1fr);max-width:1280px;margin:0 auto}
aside{border-right:1px solid var(--line);padding:24px 20px;position:sticky;top:57px;height:calc(100vh - 57px);overflow-y:auto}
#search{width:100%;min-height:48px;background:var(--panel);color:var(--text);border:1px solid var(--edge);padding:0 14px;font:inherit;margin-bottom:18px}
#search::placeholder{color:var(--muted)}
.navlink{display:block;padding:9px 10px;color:var(--muted);text-decoration:none;border-left:2px solid transparent}
.navlink:hover{color:var(--text);border-left-color:var(--text)}
main{padding:32px clamp(20px,5vw,56px) 96px;min-width:0}
.chapter{border-top:1px solid var(--line);padding:28px 0 8px}
.chapter:first-child{border-top:0;padding-top:0}
h1{font-size:clamp(30px,5vw,44px);line-height:1.1;letter-spacing:-.02em;margin:.2em 0 .6em}
h2{font-size:24px;margin:1.6em 0 .5em;scroll-margin-top:80px}
h3{font-size:18px;margin:1.4em 0 .4em;scroll-margin-top:80px}
.anchor{color:var(--faint);text-decoration:none}
p,li{color:#e5e5e5;max-width:76ch}
li{margin:.35em 0}
.tablewrap{overflow-x:auto;margin:16px 0}
table{border-collapse:collapse;min-width:480px;width:100%}
td code{white-space:nowrap}
th,td{border-bottom:1px solid var(--line);padding:9px 12px;text-align:left;vertical-align:top;font-size:15px}
th{color:var(--muted);font-size:13px;text-transform:uppercase;letter-spacing:.06em}
.codewrap{margin:16px 0;background:var(--panel);border:1px solid var(--line)}
.codehead{display:flex;justify-content:flex-end;padding:5px 6px;border-bottom:1px solid var(--line)}
pre{padding:14px 16px;overflow-x:auto;margin:0}
pre code{background:none;border:0;padding:0}
.copy{display:inline-flex;align-items:center;gap:6px;min-height:40px;padding:0 11px;background:#1c1c1c;color:var(--text);border:1px solid var(--edge);font:inherit;font-size:12.5px;font-weight:600;cursor:pointer}
.copy svg{width:14px;height:14px;flex:none}
.copy:hover{border-color:var(--text)}
.copy.copied{background:var(--text);color:#000;border-color:var(--text)}
blockquote{border-left:3px solid var(--edge);margin:16px 0;padding:4px 16px;color:var(--muted)}
hr{border:0;border-top:1px solid var(--line);margin:32px 0}
#noresults{display:none;color:var(--muted);padding:32px 0}
@media(max-width:860px){
  .layout{grid-template-columns:minmax(0,1fr)}
  #menu-btn{display:block}
  aside{position:fixed;inset:57px auto 0 0;width:min(320px,86vw);background:#000;z-index:60;transform:translateX(-105%);transition:transform .2s;height:auto}
  aside.open{transform:none;box-shadow:0 0 0 100vmax rgba(0,0,0,.6)}
  header nav a:not(:last-child){display:none}
}
</style>
</head>
<body>
<header>
  <button id="menu-btn" type="button" aria-label="Open chapters">Chapters</button>
  <img src="/logo.jpg" alt="svazer logo">
  <a class="brand" href="/">svazer <span class="slash">/</span> router</a>
  <nav><a href="/">Landing</a><a href="/dashboard">Dashboard</a><a href="/docs">Docs</a></nav>
</header>
<div class="layout">
  <aside id="sidebar">
    <input id="search" type="search" placeholder="Search docs" aria-label="Search docs">
    __NAV__
  </aside>
  <main>
    __BODY__
    <p id="noresults">No chapter matches that search.</p>
  </main>
</div>
<script nonce="__NONCE__">
"use strict";
const sidebar = document.getElementById("sidebar");
document.getElementById("menu-btn").addEventListener("click", () => sidebar.classList.toggle("open"));
sidebar.addEventListener("click", (e) => { if (e.target.closest(".navlink")) sidebar.classList.remove("open"); });
const search = document.getElementById("search");
const chapters = [...document.querySelectorAll(".chapter")];
const links = [...document.querySelectorAll(".navlink")];
search.addEventListener("input", () => {
  const q = search.value.trim().toLowerCase();
  let visible = 0;
  chapters.forEach((ch, i) => {
    const hit = !q || ch.textContent.toLowerCase().includes(q);
    ch.style.display = hit ? "" : "none";
    if (links[i]) links[i].style.display = hit ? "" : "none";
    if (hit) visible++;
  });
  document.getElementById("noresults").style.display = visible ? "none" : "block";
});
document.querySelectorAll(".copy").forEach((btn) => {
  const label = btn.querySelector("span");
  btn.addEventListener("click", async () => {
    const code = btn.closest(".codewrap").querySelector("code").textContent;
    try {
      await navigator.clipboard.writeText(code);
      label.textContent = "Copied";
      btn.classList.add("copied");
    } catch { label.textContent = "Copy failed"; }
    setTimeout(() => { label.textContent = "Copy"; btn.classList.remove("copied"); }, 1600);
  });
});
</script>
</body>
</html>
`
