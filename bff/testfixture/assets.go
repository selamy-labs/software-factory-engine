package main

import (
	"embed"
	"io/fs"
)

//go:embed static
var embeddedStatic embed.FS

func embeddedAssets() (fs.FS, error) {
	return fs.Sub(embeddedStatic, "static")
}
