// Package web holds embedded HTML templates and static assets.
package web

import (
	"embed"
	"io/fs"
)

//go:embed templates/*.html
var Templates embed.FS

//go:embed static
var static embed.FS

// Static is the static asset tree, served under /static/.
var Static, _ = fs.Sub(static, "static")
