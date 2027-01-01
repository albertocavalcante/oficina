// Package ui holds the built dashboard.
package ui

import (
	"embed"
	"io/fs"
)

// The build writes to dist. Without a build it holds only .gitkeep.
//
//go:embed all:dist
var embedded embed.FS

// Files returns the dashboard's files, with index.html at the root.
func Files() fs.FS {
	files, err := fs.Sub(embedded, "dist")
	if err != nil {
		panic(err) // the path is a constant that go:embed has checked
	}
	return files
}
