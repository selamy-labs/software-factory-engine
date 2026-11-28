package main

import (
	"embed"
	"io/fs"
)

//go:embed static
var assets embed.FS

func browserAssets() fs.FS {
	files, err := fs.Sub(assets, "static")
	if err != nil {
		panic(err)
	}
	return files
}
