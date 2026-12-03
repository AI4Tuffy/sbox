package web

import "embed"

// Assets contains the production workbench built by npm run build.
//
//go:embed dist
var Assets embed.FS
