package wzai

import (
	"embed"
	"io/fs"
)

// webUIAssets holds the embedded vben5 build (apps/web-antd/dist).
//
//go:embed all:webui_dist
var webUIAssets embed.FS

// StaticWebUI returns the embedded static bundle, or nil when the dist
// directory contains only the placeholder (webui not built).
func StaticWebUI() fs.FS {
	sub, err := fs.Sub(webUIAssets, "webui_dist")
	if err != nil {
		return nil
	}
	// If only placeholder exists there's no real bundle.
	if _, err := fs.Stat(sub, "index.html"); err != nil {
		return nil
	}
	return sub
}
