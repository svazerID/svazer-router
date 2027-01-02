// Package docs holds the user documentation as Markdown files. The same
// files are readable in the repository and embedded into the binary,
// where GET /docs renders them.
package docs

import "embed"

// FS contains every documentation chapter (*.md) in this directory.
//
//go:embed *.md
var FS embed.FS
