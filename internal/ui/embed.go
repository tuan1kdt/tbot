package ui

import (
	"embed"
	"io/fs"
)

//go:embed all:web/dist
var webDist embed.FS

var webFS fs.FS = func() fs.FS {
	sub, err := fs.Sub(webDist, "web/dist")
	if err != nil {
		panic(err)
	}
	return sub
}()
