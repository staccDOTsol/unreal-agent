//go:build !unix && !windows

package chatgptapp

func startDetached(name string, args ...string) error { return startDetachedEnv(nil, name, args...) }

func startDetachedEnv(env []string, name string, args ...string) error { return nil }
