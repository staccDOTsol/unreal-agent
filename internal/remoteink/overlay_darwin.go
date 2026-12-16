//go:build darwin && cgo

package remoteink

/*
#cgo LDFLAGS: -framework Cocoa -framework CoreGraphics
#include <stdlib.h>

void ri_overlay_run(void);
void ri_overlay_add(const char *tool, const char *color, double size, const char *pointsCsv, const char *text);
void ri_overlay_clear(void);
*/
import "C"

import (
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// AppKit must run on the process main thread; LockOSThread in init keeps the
// goroutine that reaches Run (the program's main goroutine) pinned there.
func init() { runtime.LockOSThread() }

// darwinSurface draws mirrored strokes on a click-through overlay window.
type darwinSurface struct{}

func (darwinSurface) Add(stroke Stroke) {
	points := ParsePoints(stroke.Points)
	var csv strings.Builder
	for i, p := range points {
		if i > 0 {
			csv.WriteByte(';')
		}
		csv.WriteString(strconv.FormatFloat(p.X, 'f', 1, 64))
		csv.WriteByte(',')
		csv.WriteString(strconv.FormatFloat(p.Y, 'f', 1, 64))
	}
	tool := C.CString(stroke.Tool)
	color := C.CString(stroke.Color)
	pts := C.CString(csv.String())
	text := C.CString(stroke.Text)
	defer func() {
		C.free(unsafe.Pointer(tool))
		C.free(unsafe.Pointer(color))
		C.free(unsafe.Pointer(pts))
		C.free(unsafe.Pointer(text))
	}()
	C.ri_overlay_add(tool, color, C.double(stroke.Size), pts, text)
}

func (darwinSurface) Clear() { C.ri_overlay_clear() }

// Run serves the mirrored ink API and runs the overlay until the process exits.
// It blocks; call it from main.
func Run(listen string) error {
	server := NewServer(darwinSurface{})
	serveErr := make(chan error, 1)
	go func() { serveErr <- Serve(listen, server) }()
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		<-sig
		// undraw on exit: wipe the overlay and the stored strokes
		server.ClearAll()
		time.Sleep(200 * time.Millisecond)
		os.Exit(0)
	}()
	C.ri_overlay_run()
	return <-serveErr
}
