package lanes

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// Serve runs the lane API + dashboard on listen until ctx is cancelled.
func Serve(ctx context.Context, manager *Manager, listen string, stdout, stderr io.Writer) int {
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "divebar lanes: listen %s: %v\n", listen, err)
		return 1
	}
	manager.StartGovernor(ctx)
	server := &http.Server{Handler: NewServer(manager), ReadHeaderTimeout: 15 * time.Second}
	state := manager.State()
	_, _ = fmt.Fprintf(stdout, "divebar lanes: http://%s/ screens=%d lanes=%d virtual_displays=%d quadrants=%d\n",
		listener.Addr().String(), len(state.Screens), len(state.Lanes), state.VirtualDisplays, state.Quadrants)
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		_, _ = fmt.Fprintf(stderr, "divebar lanes: %v\n", err)
		return 1
	}
	return 0
}
