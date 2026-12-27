// Package frontend embeds the Vue 3 + Vue Flow UI build output
// (frontend/dist, built from frontend-src) so the Go binary serves
// the whole console at GET / with no runtime files.
package frontend

import "embed"

//go:embed all:dist
var Dist embed.FS
