//go:build !agentkit_noui

package agentkit

import (
	"embed"
	"io/fs"
)

//go:embed all:ui/dist
var embeddedUIDistFS embed.FS

var uiDistFS fs.FS = embeddedUIDistFS
