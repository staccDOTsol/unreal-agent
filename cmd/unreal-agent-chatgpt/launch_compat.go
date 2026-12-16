package main

import (
	"context"

	"github.com/unreallabsai/unreal-agent/internal/chatgptapp"
)

type system = chatgptapp.System

func localSystem(getenv func(string) string) system { return chatgptapp.LocalSystem(getenv) }

func ensureChatGPT(ctx context.Context, sys system) error { return chatgptapp.Ensure(ctx, sys) }

func supportDir(home, goos string) string { return chatgptapp.SupportDir(home, goos) }

func installerURL(goos, goarch string) (string, error) { return chatgptapp.InstallerURL(goos, goarch) }
