package main

import "embed"

// webFS carries the UI's HTML templates (with their inline CSS and JS) inside
// the binary, so a deploy is one file plus a database.
//
//go:embed web/templates/*.html
var webFS embed.FS
