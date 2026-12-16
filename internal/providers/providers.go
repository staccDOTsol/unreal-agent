// Package providers discovers which model providers this machine can already
// use: environment keys, key files in $HOME, and useful local CLIs/logins.
package providers

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Choice is one selectable provider, ready or not.
type Choice struct {
	Name    string `json:"name"`
	Label   string `json:"label"`
	Ready   bool   `json:"ready"`
	Source  string `json:"source,omitempty"`
	KeyEnv  string `json:"key_env,omitempty"`
	KeyFile string `json:"key_file,omitempty"`
	Model   string `json:"model"`
	BaseURL string `json:"base_url"`
}

// Detect inspects env, $HOME key files, and installed CLIs. It never sends a
// request except a 300ms loopback probe for ollama.
func Detect(home string, getenv func(string) string, lookpath func(string) (string, error)) []Choice {
	if getenv == nil {
		getenv = os.Getenv
	}
	if lookpath == nil {
		lookpath = exec.LookPath
	}
	read := func(path string) string {
		data, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(data))
	}
	choices := []Choice{
		{Name: "deepseek", Model: "deepseek-flash", BaseURL: "https://api.deepseek.com/v1", KeyEnv: "DEEPSEEK_API_KEY", KeyFile: ".deepseek.key"},
		{Name: "openrouter", Model: "", BaseURL: "https://openrouter.ai/api/v1", KeyEnv: "OPENROUTER_API_KEY", KeyFile: ".openrouter.key"},
		{Name: "openai", Model: "gpt-4o", BaseURL: "https://api.openai.com/v1", KeyEnv: "OPENAI_API_KEY", KeyFile: ".openai.key"},
		{Name: "fireworks", Model: "", BaseURL: "https://api.fireworks.ai/inference/v1", KeyEnv: "FIREWORKS_API_KEY", KeyFile: ".fireworks.key"},
		{Name: "ollama", Model: "llama3.2", BaseURL: "http://localhost:11434/v1", KeyFile: ""},
	}
	for i := range choices {
		choice := &choices[i]
		if key := strings.TrimSpace(getenv(choice.KeyEnv)); key != "" {
			choice.Ready = true
			choice.Source = "env " + choice.KeyEnv
		} else if choice.KeyFile != "" {
			path := filepath.Join(home, choice.KeyFile)
			if read(path) != "" {
				choice.Ready = true
				choice.Source = "file ~/" + choice.KeyFile
				choice.KeyFile = path
			}
		}
		if choice.KeyEnv == "OPENAI_API_KEY" && !choice.Ready {
			if read(filepath.Join(home, ".codex", "auth.json")) != "" {
				choice.Source = "codex login (~/.codex/auth.json)"
			}
		}
		if choice.Name == "ollama" {
			if path, err := lookpath("ollama"); err == nil && path != "" {
				choice.Source = "cli " + path
			}
			client := &http.Client{Timeout: 300 * time.Millisecond}
			if resp, err := client.Get("http://127.0.0.1:11434/api/tags"); err == nil {
				resp.Body.Close()
				choice.Ready = true
				choice.Source = "local server :11434"
			}
		}
	}
	// CLIs/logins that exist are worth showing in the picker.
	for _, cli := range []struct{ name, label string }{
		{"codex", "codex CLI — ChatGPT login ~/.codex/auth.json"},
		{"claude", "claude CLI — ~/.claude"},
		{"grok", "grok CLI — ~/.grok"},
	} {
		if path, err := lookpath(cli.name); err == nil && path != "" {
			choices = append(choices, Choice{Name: "cli:" + cli.name, Label: cli.label, Source: path, Ready: false})
		}
	}
	return choices
}

// ApplyKey returns the key value for a choice (env or file).
func ApplyKey(choice Choice, home string, getenv func(string) string) string {
	if choice.KeyEnv != "" {
		if key := strings.TrimSpace(getenv(choice.KeyEnv)); key != "" {
			return key
		}
	}
	if choice.KeyFile != "" {
		path := choice.KeyFile
		if !filepath.IsAbs(path) {
			path = filepath.Join(home, path)
		}
		data, err := os.ReadFile(path)
		if err == nil {
			return strings.TrimSpace(string(data))
		}
	}
	return ""
}
