package gateway

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"
)

// Run is the shared CLI for `unreal-agent-gateway` and
// `unreal-agent-chatgpt --gateway`. It blocks until the context is cancelled
// (via signal when run directly).
func Run(args []string, getenv func(string) string, home string, stdout, stderr io.Writer) int {
	config := LoadConfig(getenv, home)
	flags := flag.NewFlagSet("unreal-agent-gateway", flag.ContinueOnError)
	flags.SetOutput(stderr)
	listen := flags.String("listen", config.Listen, "loopback address to listen on")
	provider := flags.String("provider", config.DefaultRoute, "default route/provider")
	model := flags.String("model", config.DefaultModel, "default upstream model")
	printOnly := flags.Bool("print", false, "print configuration and exit")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*listen) != "" {
		config.Listen = strings.TrimSpace(*listen)
	}
	if strings.TrimSpace(*provider) != "" {
		config.DefaultRoute = strings.TrimSpace(*provider)
	}
	if strings.TrimSpace(*model) != "" {
		config.DefaultModel = strings.TrimSpace(*model)
	}
	if *printOnly {
		route := config.Routes[config.DefaultRoute]
		_, _ = fmt.Fprintf(stdout, "listen=%s provider=%s wire=%s base_url=%s model=%s key=%t\n",
			config.Listen, config.DefaultRoute, firstNonEmpty(route.Wire, "responses"), route.BaseURL, config.DefaultModel, route.APIKey != "")
		return 0
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return Serve(ctx, config, stdout, stderr)
}

// Serve runs the HTTP gateway on config.Listen until ctx is cancelled.
func Serve(ctx context.Context, config Config, stdout, stderr io.Writer) int {
	listener, err := net.Listen("tcp", config.Listen)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "unreal-agent-gateway: listen %s: %v\n", config.Listen, err)
		return 1
	}
	server := &http.Server{
		Handler:           NewServer(config),
		ReadHeaderTimeout: 15 * time.Second,
	}
	route := config.Routes[config.DefaultRoute]
	_, _ = fmt.Fprintf(stdout, "unreal-agent-gateway: http://%s/v1 provider=%s wire=%s model=%s upstream=%s\n",
		listener.Addr().String(), config.DefaultRoute, firstNonEmpty(route.Wire, "responses"), config.DefaultModel, route.BaseURL)
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	err = server.Serve(listener)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		_, _ = fmt.Fprintf(stderr, "unreal-agent-gateway: %v\n", err)
		return 1
	}
	return 0
}
