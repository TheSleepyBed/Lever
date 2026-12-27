// Package templates embeds the built-in workflow templates so they
// ship inside the binary; a templates/ dir next to the executable or
// in the data dir can override/add at runtime (see compose).
package templates

import "embed"

//go:embed *.json
var FS embed.FS
