//go:build !embed_ui

package webui

import "io/fs"

func embeddedUI() fs.FS {
	return nil
}
