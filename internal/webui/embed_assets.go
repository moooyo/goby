//go:build embed_ui

package webui

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var distFS embed.FS

func embeddedUI() fs.FS {
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		return nil
	}
	return sub
}
