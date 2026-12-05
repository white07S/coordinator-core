// Package web is the status page, built (npm run build) into dist/ and embedded in the program,
// so the binary serves it with nothing beside it. dist/ is committed; CI rebuilds it and fails
// when it differs from the sources. WEB_DIR, when set, serves a page from a folder instead.
package web

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var files embed.FS

// Dist is the built page: index.html and its assets.
func Dist() fs.FS {
	d, err := fs.Sub(files, "dist")
	if err != nil {
		panic(err) // dist is embedded at build time
	}
	return d
}
