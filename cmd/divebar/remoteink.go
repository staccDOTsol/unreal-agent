package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/unreallabsai/unreal-agent/internal/remoteink"
	"github.com/unreallabsai/unreal-agent/internal/settings"
)

// remoteInkCommand runs the receiving end of remote ink mirroring: a loopback
// HTTP server (default 127.0.0.1:8791) plus a click-through overlay window on
// macOS that draws the mirrored computer.ink strokes.
func remoteInkCommand(home string, args []string, stdout, stderr io.Writer) int {
	listen := "127.0.0.1:8791"
	if cfg, err := settings.Load(home); err == nil {
		if cfg.Screencontroller.Listen != "" {
			// keep a distinct port from the screencapture service; ink uses 8791
			_ = cfg
		}
	}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--listen", "-listen":
			if i+1 < len(args) {
				listen = args[i+1]
				i++
			}
		default:
			if strings.HasPrefix(args[i], "--listen=") {
				listen = strings.TrimPrefix(args[i], "--listen=")
			}
		}
	}
	fmt.Fprintf(stdout, "remoteink: serving mirrored ink on http://%s/ink (POST) health=http://%s/health\n", listen, listen)
	if err := remoteink.Run(listen); err != nil {
		fmt.Fprintf(stderr, "divebar: remoteink: %v\n", err)
		return 1
	}
	return 0
}
