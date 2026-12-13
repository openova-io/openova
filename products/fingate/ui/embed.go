// Package ui holds the screens of the developer portal: the page, its style sheet and the
// scripts compiled from src/ by `npm run build` into web/. fingate-portal serves them.
package ui

import "embed"

// Web is the folder of the screens; fs.Sub(Web, "web") is its root.
//
//go:embed web
var Web embed.FS
