//go:build !darwin || !cgo

package remoteink

import "fmt"

// Run serves the mirrored ink API without a visual overlay on non-macOS builds.
func Run(listen string) error {
	fmt.Println(`{"service":"remoteink","overlay":false,"note":"overlay drawing is macOS-only; accepting ink headless"}`)
	return Listen(listen, nil)
}
