package web

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var files embed.FS

// Assets contains the frontend built with Vite+ before compiling the server.
func Assets() fs.FS {
	assets, err := fs.Sub(files, "dist")
	if err != nil {
		panic(err)
	}
	return assets
}
