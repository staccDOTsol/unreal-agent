package gateway

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Route is one OpenAI-shaped upstream. Wire is "responses" (default) or
// "chat"; the gateway translates between the two when they differ from the
// endpoint the caller used.
type Route struct {
	Name    string
	BaseURL string
	APIKey  string
	Model   string
	Wire    string
	Headers map[string]string
}

// Config is the local gateway configuration. It is deliberately generic:
// providers can come from the built-in presets, a JSON config file, or the
// UNREAL_GATEWAY_* environment variables.
type Config struct {
	Listen       string
	DefaultRoute string
	DefaultModel string
	Routes       map[string]Route
	// ModelAliases maps an exact incoming model id to "route:model" or "model".
	ModelAliases map[string]string
	Client       *http.Client
	// SelectionPath pins the provider/model chosen via /model or the CLI.
	SelectionPath string
}

const (
	defaultListen  = "127.0.0.1:8484"
	defaultTimeout = 30 * time.Minute
)

type fileConfig struct {
	Listen       string               `json:"listen"`
	DefaultRoute string               `json:"default_route"`
	DefaultModel string               `json:"default_model"`
	Routes       map[string]fileRoute `json:"routes"`
	ModelAliases map[string]string    `json:"model_aliases"`
}

type fileRoute struct {
	BaseURL    string            `json:"base_url"`
	APIKey     string            `json:"api_key"`
	APIKeyEnv  string            `json:"api_key_env"`
	APIKeyFile string            `json:"api_key_file"`
	Model      string            `json:"model"`
	Wire       string            `json:"wire"`
	Headers    map[string]string `json:"headers"`
}

// LoadConfig builds a config from env plus an optional JSON config file. It
// never contacts the network.
//
// Config file: UNREAL_GATEWAY_CONFIG or ~/.unreal-agent/gateway.json.
// Environment wins over the file; the file wins over built-in presets.
func LoadConfig(getenv func(string) string, home string) Config {
	if getenv == nil {
		getenv = os.Getenv
	}
	if strings.TrimSpace(home) == "" {
		home, _ = os.UserHomeDir()
	}
	env := func(name string) string { return strings.TrimSpace(getenv(name)) }
	readFileKey := func(path string) string {
		if path == "" {
			return ""
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(home, path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(data))
	}
	readKey := func(envName, fileName string) string {
		if v := env(envName); v != "" {
			return v
		}
		if fileName == "" || home == "" {
			return ""
		}
		return readFileKey(filepath.Join(home, fileName))
	}

	// Built-in presets are just convenience defaults; any route can be replaced
	// by a config file entry or a custom upstream env.
	presets := map[string]Route{}
	addPreset := func(name string, route Route) {
		route.Name = name
		route.Wire = firstNonEmpty(route.Wire, "responses")
		route.BaseURL = strings.TrimRight(route.BaseURL, "/")
		presets[name] = route
	}
	addPreset("deepseek", Route{
		BaseURL: firstNonEmpty(env("DEEPSEEK_BASE_URL"), "https://api.deepseek.com/v1"),
		APIKey:  readKey("DEEPSEEK_API_KEY", ".deepseek.key"),
		Model:   firstNonEmpty(env("DEEPSEEK_MODEL"), "deepseek-flash"),
		Wire:    firstNonEmpty(env("DEEPSEEK_WIRE"), "responses"),
	})
	addPreset("openrouter", Route{
		BaseURL: firstNonEmpty(env("OPENROUTER_BASE_URL"), "https://openrouter.ai/api/v1"),
		APIKey:  readKey("OPENROUTER_API_KEY", ".openrouter.key"),
		Model:   env("OPENROUTER_MODEL"),
		Wire:    firstNonEmpty(env("OPENROUTER_WIRE"), "responses"),
	})
	addPreset("openai", Route{
		BaseURL: firstNonEmpty(env("OPENAI_BASE_URL"), "https://api.openai.com/v1"),
		APIKey:  env("OPENAI_API_KEY"),
		Model:   firstNonEmpty(env("OPENAI_MODEL"), "gpt-6-astra"),
		Wire:    firstNonEmpty(env("OPENAI_WIRE"), "responses"),
	})
	addPreset("fireworks", Route{
		BaseURL: firstNonEmpty(env("FIREWORKS_BASE_URL"), "https://api.fireworks.ai/inference/v1"),
		APIKey:  readKey("FIREWORKS_API_KEY", ""),
		Model:   env("FIREWORKS_MODEL"),
		Wire:    firstNonEmpty(env("FIREWORKS_WIRE"), "responses"),
	})
	addPreset("ollama", Route{
		BaseURL: firstNonEmpty(env("OLLAMA_BASE_URL"), "http://localhost:11434/v1"),
		Model:   firstNonEmpty(env("OLLAMA_MODEL"), "llama3.2"),
		Wire:    firstNonEmpty(env("OLLAMA_WIRE"), "responses"),
	})

	routes := map[string]Route{}
	for name, route := range presets {
		routes[name] = route
	}
	aliases := map[string]string{}
	listen := defaultListen
	defaultRoute := ""
	defaultModel := ""

	configPath := env("UNREAL_GATEWAY_CONFIG")
	if configPath == "" && home != "" {
		candidate := filepath.Join(home, ".unreal-agent", "gateway.json")
		if _, err := os.Stat(candidate); err == nil {
			configPath = candidate
		}
	}
	if configPath != "" {
		if !filepath.IsAbs(configPath) {
			configPath = filepath.Join(home, configPath)
		}
		if data, err := os.ReadFile(configPath); err == nil {
			var file fileConfig
			if json.Unmarshal(data, &file) == nil {
				if strings.TrimSpace(file.Listen) != "" {
					listen = strings.TrimSpace(file.Listen)
				}
				defaultRoute = strings.TrimSpace(file.DefaultRoute)
				defaultModel = strings.TrimSpace(file.DefaultModel)
				for name, raw := range file.Routes {
					route := Route{
						Name: name, BaseURL: strings.TrimRight(strings.TrimSpace(raw.BaseURL), "/"),
						APIKey: strings.TrimSpace(raw.APIKey), Model: strings.TrimSpace(raw.Model),
						Wire: firstNonEmpty(strings.TrimSpace(raw.Wire), "responses"), Headers: raw.Headers,
					}
					if route.APIKey == "" && raw.APIKeyEnv != "" {
						route.APIKey = env(raw.APIKeyEnv)
					}
					if route.APIKey == "" && raw.APIKeyFile != "" {
						route.APIKey = readFileKey(raw.APIKeyFile)
					}
					routes[name] = route
				}
				for name, target := range file.ModelAliases {
					aliases[name] = target
				}
			}
		}
	}

	if base := env("UNREAL_GATEWAY_UPSTREAM_URL"); base != "" {
		name := firstNonEmpty(env("UNREAL_GATEWAY_UPSTREAM_NAME"), "custom")
		routes[name] = Route{
			Name: name, BaseURL: strings.TrimRight(base, "/"),
			APIKey: env("UNREAL_GATEWAY_UPSTREAM_KEY"),
			Model:  env("UNREAL_GATEWAY_UPSTREAM_MODEL"),
			Wire:   firstNonEmpty(env("UNREAL_GATEWAY_UPSTREAM_WIRE"), "responses"),
		}
		defaultRoute = firstNonEmpty(env("UNREAL_GATEWAY_PROVIDER"), defaultRoute, name)
	}

	if configured := env("UNREAL_GATEWAY_PROVIDER"); configured != "" {
		defaultRoute = configured
	}
	if configured := env("UNREAL_HARNESS_LLM_PROVIDER"); configured != "" && defaultRoute == "" {
		defaultRoute = configured
	}
	if defaultRoute == "" {
		// Pick the first route that actually looks usable, so a fresh checkout
		// works with whichever provider key is present.
		for _, name := range []string{"deepseek", "openrouter", "openai", "fireworks", "ollama"} {
			route := routes[name]
			if route.APIKey != "" || name == "ollama" {
				defaultRoute = name
				break
			}
		}
	}
	if defaultRoute == "" {
		defaultRoute = "deepseek"
	}
	if _, ok := routes[defaultRoute]; !ok {
		routes[defaultRoute] = Route{Name: defaultRoute, Wire: "responses"}
	}
	if base := env("UNREAL_HARNESS_LLM_BASE_URL"); base != "" {
		r := routes[defaultRoute]
		r.BaseURL = strings.TrimRight(base, "/")
		routes[defaultRoute] = r
	}
	if key := env("UNREAL_HARNESS_LLM_API_KEY"); key != "" {
		r := routes[defaultRoute]
		r.APIKey = key
		routes[defaultRoute] = r
	}
	if model := env("UNREAL_HARNESS_LLM_MODEL"); model != "" {
		r := routes[defaultRoute]
		r.Model = model
		routes[defaultRoute] = r
	}
	defaultModel = firstNonEmpty(env("UNREAL_GATEWAY_MODEL"), env("UNREAL_HARNESS_LLM_MODEL"), defaultModel, routes[defaultRoute].Model)

	if raw := env("UNREAL_GATEWAY_MODEL_MAP"); raw != "" {
		var extra map[string]string
		if json.Unmarshal([]byte(raw), &extra) == nil {
			for name, target := range extra {
				aliases[name] = target
			}
		}
	}
	listenValue := firstNonEmpty(env("UNREAL_GATEWAY_LISTEN"), listen, defaultListen)

	client := &http.Client{}
	if timeout := env("UNREAL_GATEWAY_TIMEOUT"); timeout != "" {
		if d, err := time.ParseDuration(timeout); err == nil && d > 0 {
			client.Timeout = d
		}
	}
	if client.Timeout == 0 {
		client.Timeout = defaultTimeout
	}
	selectionPath := filepath.Join(home, ".unreal-agent", "selection.json")
	if strings.TrimSpace(home) == "" {
		selectionPath = ""
	}
	if selection := LoadSelection(selectionPath); selectionPath != "" {
		if selection.Provider != "" && env("UNREAL_GATEWAY_PROVIDER") == "" {
			if _, ok := routes[selection.Provider]; ok {
				defaultRoute = selection.Provider
			}
		}
		if selection.Model != "" && env("UNREAL_GATEWAY_MODEL") == "" && env("UNREAL_HARNESS_LLM_MODEL") == "" {
			defaultModel = selection.Model
		}
	}

	return Config{
		SelectionPath: selectionPath,
		Listen:        listenValue,
		DefaultRoute:  defaultRoute,
		DefaultModel:  defaultModel,
		Routes:        routes,
		ModelAliases:  aliases,
		Client:        client,
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// Resolve chooses a route and the upstream model for an incoming model id.
// Explicit "route:model" wins, then aliases, then OpenAI/Codex-looking ids map
// to the configured default model. Other ids pass through to the default route
// so a user can type `/model deepseek-v4-pro` and get that model directly.
func (config Config) Resolve(incoming string) (Route, string, error) {
	model := strings.TrimSpace(incoming)
	if model == "" {
		model = config.DefaultModel
	}
	if target, ok := config.ModelAliases[model]; ok {
		model = target
	}
	routeName := config.DefaultRoute
	routeModel := config.DefaultModel
	if name, rest, ok := strings.Cut(model, ":"); ok {
		if _, exists := config.Routes[name]; exists {
			routeName = name
			model = rest
			routeModel = config.Routes[name].Model
			if routeModel == "" {
				routeModel = config.DefaultModel
			}
		}
	}
	route, ok := config.Routes[routeName]
	if !ok {
		return Route{}, "", &Error{Code: "unknown_provider", Message: "unknown gateway provider " + routeName}
	}
	if strings.TrimSpace(route.BaseURL) == "" {
		return Route{}, "", &Error{Code: "provider_not_configured", Message: "gateway provider " + routeName + " has no base URL"}
	}
	switch {
	case looksLikeOpenAIModel(model):
		return route, firstNonEmpty(routeModel, config.DefaultModel, route.Model), nil
	case strings.TrimSpace(model) == "":
		return route, firstNonEmpty(route.Model, config.DefaultModel), nil
	default:
		return route, model, nil
	}
}

func looksLikeOpenAIModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	for _, prefix := range []string{"gpt-", "chatgpt-", "codex-", "o1", "o3", "o4"} {
		if strings.HasPrefix(m, prefix) {
			return true
		}
	}
	return false
}

// Error is an OpenAI-shaped error surfaced by the gateway.
type Error struct {
	Status  int
	Code    string
	Message string
	Type    string
	Param   string
}

func (err *Error) Error() string { return err.Message }

func (err *Error) openAI() map[string]any {
	body := map[string]any{"message": err.Message}
	if err.Code != "" {
		body["code"] = err.Code
	}
	if err.Type != "" {
		body["type"] = err.Type
	} else {
		body["type"] = "invalid_request_error"
	}
	if err.Param != "" {
		body["param"] = err.Param
	}
	return map[string]any{"error": body}
}

func (err *Error) status() int {
	if err.Status != 0 {
		return err.Status
	}
	return http.StatusBadRequest
}
