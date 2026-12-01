// Package webassets embeds templates and static files of the web interface.
package webassets

import "embed"

// FS contains templates/ and static/.
//
//go:embed templates static
var FS embed.FS
