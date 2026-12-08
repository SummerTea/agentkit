//go:build agentkit_noui

package agentkit

import "io/fs"

var uiDistFS fs.FS = nil
