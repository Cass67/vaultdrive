package web

import (
	"embed"
	"io/fs"
)

//go:embed static/*
var staticFiles embed.FS

// FS returns the embedded static web assets rooted at static/.
func FS() (fs.FS, error) {
	return fs.Sub(staticFiles, "static")
}
