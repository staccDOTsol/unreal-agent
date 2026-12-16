//go:build !darwin || !cgo

package remoteink

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// Run serves the mirrored ink API without a visual overlay on non-macOS builds.
func Run(listen string) error {
	fmt.Println(`{"service":"remoteink","overlay":false,"note":"overlay drawing is macOS-only; accepting ink headless"}`)
	server := NewServer(nil)
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		<-sig
		server.ClearAll()
		time.Sleep(150 * time.Millisecond)
		os.Exit(0)
	}()
	return Serve(listen, server)
}
