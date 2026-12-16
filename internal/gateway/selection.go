package gateway

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Selection is the user's pinned provider/model, shared with the CLI and
// updated by the `/model <id>` chat command without restarting the gateway.
type Selection struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
}

// LoadSelection reads a selection file; a missing or broken file is empty.
func LoadSelection(path string) Selection {
	if strings.TrimSpace(path) == "" {
		return Selection{}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Selection{}
	}
	var selection Selection
	if json.Unmarshal(data, &selection) != nil {
		return Selection{}
	}
	return selection
}

// SaveSelection writes the selection file.
func SaveSelection(path string, selection Selection) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(selection, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

// choicesText lists the available provider:model rows and the current pin.
func (server *Server) choicesText() string {
	server.mu.RLock()
	selection := server.selection
	server.mu.RUnlock()
	effective := server.effectiveConfig()
	current := effective.DefaultRoute + ":" + effective.DefaultModel
	var builder strings.Builder
	builder.WriteString("Model: " + current)
	if selection.Model != "" || selection.Provider != "" {
		builder.WriteString(" (pinned)")
	}
	builder.WriteString("\nChoices:\n")
	names := make([]string, 0, len(effective.Routes))
	for name := range effective.Routes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		route := effective.Routes[name]
		model := route.Model
		if model == "" {
			model = effective.DefaultModel
		}
		state := "no key"
		if route.APIKey != "" || name == "ollama" {
			state = "ready"
		}
		builder.WriteString("  " + name + ":" + model + "  (" + state + ")\n")
	}
	aliases := make([]string, 0, len(effective.ModelAliases))
	for alias := range effective.ModelAliases {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	if len(aliases) > 0 {
		builder.WriteString("Aliases: " + strings.Join(aliases, ", ") + "\n")
	}
	builder.WriteString("Use /model <provider:model> or /model <model>, /model reset to clear.")
	return builder.String()
}

// modelCommand parses a `/model` chat line. It returns the reply and whether
// the line was a model command at all.
func (server *Server) modelCommand(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	lower := strings.ToLower(trimmed)
	if !strings.HasPrefix(lower, "/model") && !strings.HasPrefix(lower, "\\model") {
		return "", false
	}
	arg := strings.TrimSpace(trimmed[len("/model"):])
	switch strings.ToLower(arg) {
	case "", "list", "?":
		return server.choicesText(), true
	case "reset", "off", "clear":
		server.mu.Lock()
		server.selection = Selection{}
		path := server.config.SelectionPath
		server.mu.Unlock()
		_ = SaveSelection(path, Selection{})
		return "Model pin cleared. Using " + server.effectiveConfig().DefaultRoute + ":" + server.effectiveConfig().DefaultModel, true
	}
	effective := server.effectiveConfig()
	provider := effective.DefaultRoute
	model := arg
	if name, rest, ok := strings.Cut(arg, ":"); ok {
		if _, exists := effective.Routes[name]; exists && strings.TrimSpace(rest) != "" {
			provider, model = name, strings.TrimSpace(rest)
		}
	}
	if target, ok := effective.ModelAliases[model]; ok {
		model = target
		if name, rest, ok := strings.Cut(model, ":"); ok {
			if _, exists := effective.Routes[name]; exists {
				provider, model = name, rest
			}
		}
	}
	if strings.TrimSpace(model) == "" {
		return "Usage: /model <provider:model> | /model <model> | /model reset", true
	}
	selection := Selection{Provider: provider, Model: model}
	server.mu.Lock()
	server.selection = selection
	path := server.config.SelectionPath
	server.mu.Unlock()
	_ = SaveSelection(path, selection)
	return "Model → " + provider + ":" + model + " (saved)", true
}

// effectiveConfig applies the in-memory selection over the startup config.
func (server *Server) effectiveConfig() Config {
	server.mu.RLock()
	selection := server.selection
	server.mu.RUnlock()
	config := server.config
	if selection.Provider != "" {
		if _, ok := config.Routes[selection.Provider]; ok {
			config.DefaultRoute = selection.Provider
			if route := config.Routes[selection.Provider]; route.Model != "" && selection.Model == "" {
				config.DefaultModel = route.Model
			}
		}
	}
	if selection.Model != "" {
		config.DefaultModel = selection.Model
	}
	return config
}
