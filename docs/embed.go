// Package docs exposes Gust's embedded documentation files.
package docs

import "embed"

// Man holds the manual pages under docs/man.
//
//go:embed man/*.txt
var Man embed.FS
