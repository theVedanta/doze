// Package web embeds the single-file mobile web UI served by the daemon.
package web

import _ "embed"

// Index is the HTML of the UI.
//
//go:embed index.html
var Index []byte
