// Command unreal-agent-gateway runs a local OpenAI-compatible gateway.
//
// Point Codex, ChatGPT desktop's Codex side, or any OpenAI SDK at
// http://127.0.0.1:8484/v1 and it translates Responses and Chat Completions
// requests to whichever provider/model you configure.
package main

import (
	"os"

	"github.com/unreallabsai/unreal-agent/internal/gateway"
)

func main() {
	home, _ := os.UserHomeDir()
	os.Exit(gateway.Run(os.Args[1:], os.Getenv, home, os.Stdout, os.Stderr))
}
