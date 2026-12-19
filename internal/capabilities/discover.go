package capabilities

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func hostReachable(hostport string, timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	conn, err := net.DialTimeout("tcp", hostport, timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// claudeLoggedIn asks the Claude Code CLI itself whether it has usable
// credentials. Metadata in ~/.claude.json (oauthAccount) outlives the login
// session and is not proof that `claude -p` works.
func claudeLoggedIn(path string) (bool, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "auth", "status")
	cmd.Env = append(os.Environ(), "NO_COLOR=1")
	// claude auth status exits 1 when logged out but still prints the JSON
	// verdict ({loggedIn:false,...}); parse stdout regardless of exit code.
	out, _ := cmd.CombinedOutput()
	var st struct {
		LoggedIn bool `json:"loggedIn"`
	}
	if json.Unmarshal(out, &st) != nil {
		i := strings.Index(string(out), "{")
		j := strings.LastIndex(string(out), "}")
		if i < 0 || j <= i || json.Unmarshal(out[i:j+1], &st) != nil {
			return false, false
		}
	}
	return st.LoggedIn, true
}

// Specs returns the built-in index of known agentic CLIs, desktop apps and APIs.
func Specs() []ToolSpec {
	return []ToolSpec{
		{
			ID: "claude", Label: "Claude Code", Kind: "cli", Binary: "claude", VersionArgs: []string{"--version"},
			RunArgs: []string{"-p", "{prompt}"}, UpgradeCmd: "claude update", InstallCmd: "curl -fsSL https://claude.ai/install.sh | bash",
			LoginHint: "claude auth login  (or open Claude Code and sign in; OAuth account/plan auto-syncs from ~/.claude.json)",
			CostTier:  "subscription",
			Roles:     map[string]float64{"reviewer": 0.98, "adversarial": 0.96, "coder": 0.95, "planner": 0.93, "researcher": 0.86, "summarizer": 0.9, "bulk": 0.55, "default": 0.95},
		},
		{
			ID: "codex", Label: "Codex CLI (ChatGPT)", Kind: "cli", Binary: "codex", VersionArgs: []string{"--version"},
			RunArgs: []string{"exec", "{prompt}"}, UpgradeCmd: "codex update", InstallCmd: "npm install -g @openai/codex",
			LoginHint: "codex login  (OAuth plan auto-syncs from ~/.codex/auth.json)",
			CostTier:  "subscription",
			Roles:     map[string]float64{"reviewer": 0.95, "adversarial": 0.93, "coder": 0.96, "planner": 0.92, "researcher": 0.84, "summarizer": 0.86, "bulk": 0.55, "default": 0.93},
		},
		{
			ID: "grok", Label: "Grok CLI (xAI)", Kind: "cli", Binary: "grok", VersionArgs: []string{"--version"},
			RunArgs: []string{"-p", "{prompt}"}, UpgradeCmd: "grok update",
			LoginHint: "grok --oauth  (OAuth auto-syncs from ~/.grok/auth.json)",
			CostTier:  "subscription",
			Roles:     map[string]float64{"reviewer": 0.88, "adversarial": 0.92, "coder": 0.82, "planner": 0.84, "researcher": 0.92, "summarizer": 0.82, "bulk": 0.65, "default": 0.86},
		},
		{
			ID: "pi", Label: "Pi coding agent", Kind: "cli", Binary: "pi", VersionArgs: []string{"--version"},
			RunArgs: []string{"-p", "{prompt}"}, UpgradeCmd: "pi update", InstallCmd: "npm install -g @earendil-works/pi-coding-agent",
			LoginHint: "pi auth login deepseek  (DeepSeek is the cheap frontier workhorse in pi)",
			CostTier:  "cheap",
			Roles:     map[string]float64{"reviewer": 0.68, "adversarial": 0.62, "coder": 0.82, "planner": 0.72, "researcher": 0.74, "summarizer": 0.84, "bulk": 0.96, "default": 0.82},
		},
		{
			ID: "cursor-agent", Label: "Cursor Agent CLI", Kind: "cli", Binary: "cursor-agent", VersionArgs: []string{"--version"},
			RunArgs: []string{"-p", "{prompt}", "--output-format", "text"}, UpgradeCmd: "cursor-agent update",
			LoginHint: "cursor-agent login  (OAuth/Cursor account; overage plans are auto-deprioritized)",
			CostTier:  "subscription",
			Roles:     map[string]float64{"reviewer": 0.78, "adversarial": 0.72, "coder": 0.9, "planner": 0.78, "researcher": 0.76, "summarizer": 0.78, "bulk": 0.5, "default": 0.8},
		},
		{
			ID: "opencode", Label: "OpenCode", Kind: "cli", Binary: "opencode", VersionArgs: []string{"--version"},
			RunArgs: []string{"run", "{prompt}"}, UpgradeCmd: "opencode upgrade", InstallCmd: "npm install -g opencode-ai",
			LoginHint: "opencode auth login", CostTier: "subscription",
			Roles: map[string]float64{"reviewer": 0.8, "adversarial": 0.78, "coder": 0.86, "planner": 0.8, "researcher": 0.78, "summarizer": 0.78, "bulk": 0.55, "default": 0.82},
		},
		{
			ID: "gemini", Label: "Gemini CLI", Kind: "cli", Binary: "gemini", VersionArgs: []string{"--version"},
			RunArgs: []string{"-p", "{prompt}"}, UpgradeCmd: "npm install -g @google/gemini-cli@latest", InstallCmd: "npm install -g @google/gemini-cli",
			LoginHint: "gemini  (sign in with Google OAuth)", CostTier: "subscription",
			Roles: map[string]float64{"reviewer": 0.86, "adversarial": 0.84, "coder": 0.82, "planner": 0.86, "researcher": 0.9, "summarizer": 0.86, "bulk": 0.7, "default": 0.85},
		},
		{
			ID: "aider", Label: "Aider", Kind: "cli", Binary: "aider", VersionArgs: []string{"--version"},
			RunArgs: []string{"--message", "{prompt}", "--yes"}, InstallCmd: "python3 -m pip install aider-install && aider-install",
			LoginHint: "set provider key in ~/.aider.conf.yml or env", CostTier: "cheap",
			Roles: map[string]float64{"reviewer": 0.66, "adversarial": 0.6, "coder": 0.82, "planner": 0.66, "researcher": 0.62, "summarizer": 0.68, "bulk": 0.8, "default": 0.72},
		},
		{
			ID: "goose", Label: "Goose", Kind: "cli", Binary: "goose", VersionArgs: []string{"--version"},
			RunArgs: []string{"run", "-t", "{prompt}"}, UpgradeCmd: "brew upgrade block-goose-cli", InstallCmd: "brew install block-goose-cli",
			LoginHint: "goose configure  (providers detected in ~/.config/goose)", CostTier: "subscription",
			Roles: map[string]float64{"reviewer": 0.76, "adversarial": 0.72, "coder": 0.8, "planner": 0.78, "researcher": 0.76, "summarizer": 0.76, "bulk": 0.62, "default": 0.78},
		},
		{
			ID: "aichat", Label: "aichat", Kind: "cli", Binary: "aichat", VersionArgs: []string{"--version"},
			InstallCmd: "cargo install aichat", LoginHint: "aichat --login", CostTier: "cheap",
			Roles: map[string]float64{"reviewer": 0.45, "adversarial": 0.4, "coder": 0.45, "planner": 0.4, "researcher": 0.45, "summarizer": 0.5, "bulk": 0.55, "default": 0.45},
		},
		{
			ID: "antigravity", Label: "Antigravity (desktop)", Kind: "app", AppPath: "/Applications/Antigravity.app",
			LoginHint: "open Antigravity.app and sign in", CostTier: "subscription",
			Roles: map[string]float64{"reviewer": 0.88, "adversarial": 0.86, "coder": 0.9, "planner": 0.88, "researcher": 0.84, "summarizer": 0.82, "bulk": 0.5, "default": 0.88},
		},
		{
			ID: "claude-desktop", Label: "Claude Desktop", Kind: "app", AppPath: "/Applications/Claude.app",
			LoginHint: "open Claude.app and sign in", CostTier: "subscription",
			Roles: map[string]float64{"reviewer": 0.9, "adversarial": 0.88, "coder": 0.82, "planner": 0.88, "researcher": 0.86, "summarizer": 0.88, "bulk": 0.4, "default": 0.86},
		},
		{
			ID: "chatgpt-desktop", Label: "ChatGPT Desktop", Kind: "app", AppPath: "/Applications/ChatGPT.app",
			LoginHint: "open ChatGPT.app and sign in", CostTier: "subscription",
			Roles: map[string]float64{"reviewer": 0.86, "adversarial": 0.84, "coder": 0.78, "planner": 0.86, "researcher": 0.86, "summarizer": 0.86, "bulk": 0.45, "default": 0.84},
		},
		{
			ID: "deepseek-api", Label: "DeepSeek API (cheap worker)", Kind: "api",
			LoginHint: "set DEEPSEEK_API_KEY or ~/.deepseek.key", CostTier: "cheap",
			Roles: map[string]float64{"reviewer": 0.6, "adversarial": 0.55, "coder": 0.75, "planner": 0.66, "researcher": 0.64, "summarizer": 0.8, "bulk": 0.9, "default": 0.72},
		},
		{
			ID: "ollama", Label: "Ollama (local model)", Kind: "cli", Binary: "ollama", VersionArgs: []string{"--version"},
			RunArgs: []string{"run", "{model}", "{prompt}"}, UpgradeCmd: "brew upgrade ollama", InstallCmd: "brew install ollama",
			LoginHint: "start `ollama serve` and `ollama pull llama3.2` (or set OLLAMA_HOST/OLLAMA_MODEL)",
			CostTier:  "free",
			Roles:     map[string]float64{"reviewer": 0.62, "adversarial": 0.58, "coder": 0.68, "planner": 0.62, "researcher": 0.65, "summarizer": 0.78, "bulk": 0.9, "default": 0.68},
		},
	}
}

func readJSONMap(path string) map[string]any {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out map[string]any
	if json.Unmarshal(data, &out) != nil {
		return nil
	}
	return out
}

func strField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func sanitizeVersion(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r", "\n"))
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(strings.ToLower(line), "warning:") {
			continue
		}
		if len(line) > 160 {
			line = line[:160]
		}
		return line
	}
	return ""
}

func detectClaude(home string) AuthInfo {
	cfg := readJSONMap(filepath.Join(home, ".claude.json"))
	if cfg == nil {
		return AuthInfo{}
	}
	oa, _ := cfg["oauthAccount"].(map[string]any)
	if oa == nil {
		return AuthInfo{}
	}
	email := strField(oa, "emailAddress")
	plan := strField(oa, "planDisplayName")
	tier := strField(oa, "organizationRateLimitTier")
	orgType := strField(oa, "organizationType")
	org := strField(oa, "organizationName")
	billing := strField(oa, "billingType")
	info := AuthInfo{Configured: email != "" || strField(oa, "accountUuid") != "", Source: "~/.claude.json oauthAccount",
		Email: email, Account: email, Org: org, Plan: plan, Tier: tier, AuthMode: "oauth"}
	if info.Plan == "" {
		info.Plan = orgType
	}
	info.Detail = map[string]string{}
	if orgType != "" {
		info.Detail["organization_type"] = orgType
	}
	if billing != "" {
		info.Detail["billing_type"] = billing
	}
	if v, ok := oa["hasExtraUsageEnabled"].(bool); ok {
		info.Detail["extra_usage_enabled"] = boolStr(v)
	}
	return info
}

func boolStr(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

func jwtClaims(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil
	}
	payload := parts[1]
	if pad := len(payload) % 4; pad != 0 {
		payload += strings.Repeat("=", 4-pad)
	}
	data, err := base64.URLEncoding.DecodeString(payload)
	if err != nil {
		data, err = base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			return nil
		}
	}
	var out map[string]any
	if json.Unmarshal(data, &out) != nil {
		return nil
	}
	return out
}

// parseAuthTime parses the timestamp formats used by OAuth/JWT metadata.
func parseAuthTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// jwtExpiry extracts and parses the standard JWT "exp" claim.
func jwtExpiry(claims map[string]any) (time.Time, bool) {
	if claims == nil {
		return time.Time{}, false
	}
	v, ok := claims["exp"]
	if !ok {
		return time.Time{}, false
	}
	switch n := v.(type) {
	case float64:
		return time.Unix(int64(n), 0).UTC(), true
	case int64:
		return time.Unix(n, 0).UTC(), true
	case int:
		return time.Unix(int64(n), 0).UTC(), true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return time.Unix(i, 0).UTC(), true
		}
	case string:
		var sec int64
		if _, err := fmt.Sscanf(strings.TrimSpace(n), "%d", &sec); err == nil && sec > 0 {
			return time.Unix(sec, 0).UTC(), true
		}
	}
	return time.Time{}, false
}

func detectCodex(home string, getenv func(string) string) AuthInfo {
	auth := readJSONMap(filepath.Join(home, ".codex", "auth.json"))
	info := AuthInfo{}
	now := time.Now()
	expiredReason := ""
	if auth != nil {
		info.AuthMode = strField(auth, "auth_mode")
		tokens, _ := auth["tokens"].(map[string]any)
		if tokens != nil {
			if info.Detail == nil {
				info.Detail = map[string]string{}
			}
			id, _ := tokens["id_token"].(string)
			access, _ := tokens["access_token"].(string)
			if id != "" {
				if claims := jwtClaims(id); claims != nil {
					info.Email = strField(claims, "email")
					if exp, ok := jwtExpiry(claims); ok {
						info.Detail["id_token_expires_at"] = exp.UTC().Format(time.RFC3339)
						if !exp.After(now) {
							info.Detail["id_token_expired"] = "true"
							if access == "" {
								expiredReason = "id_token expired"
							}
						}
					}
					if authClaim, ok := claims["https://api.openai.com/auth"].(map[string]any); ok {
						info.Plan = strField(authClaim, "chatgpt_plan_type")
						if until := strField(authClaim, "chatgpt_subscription_active_until"); until != "" {
							info.Detail["subscription_active_until"] = until
							if t, ok := parseAuthTime(until); ok && !t.After(now) {
								info.Detail["subscription_expired"] = "true"
								if expiredReason == "" {
									expiredReason = "ChatGPT subscription expired"
								}
							}
						}
						if orgs, ok := authClaim["organizations"].([]any); ok && len(orgs) > 0 {
							if first, ok := orgs[0].(map[string]any); ok {
								info.Org = strField(first, "title")
							}
						}
					}
				}
			}
			if access != "" {
				if claims := jwtClaims(access); claims != nil {
					if exp, ok := jwtExpiry(claims); ok {
						info.Detail["access_token_expires_at"] = exp.UTC().Format(time.RFC3339)
						if !exp.After(now) {
							info.Detail["access_token_expired"] = "true"
							expiredReason = "access_token expired"
						}
					}
				}
			}
			if apiKey, _ := auth["OPENAI_API_KEY"].(string); apiKey != "" && !info.Configured {
				info.AuthMode = "api_key"
			}
			info.Configured = len(tokens) > 0 || strField(auth, "OPENAI_API_KEY") != ""
			info.Source = "~/.codex/auth.json"
			if info.Account == "" {
				info.Account = firstNonEmpty(info.Email, info.Org)
			}
		}
	}
	if !info.Configured && strings.TrimSpace(getenv("OPENAI_API_KEY")) != "" {
		info = AuthInfo{Configured: true, Source: "env OPENAI_API_KEY", AuthMode: "api_key", Account: "env"}
	}
	if info.Configured && expiredReason != "" {
		info.Configured = false
		if info.Detail == nil {
			info.Detail = map[string]string{}
		}
		info.Detail["expired"] = "true"
		info.Detail["expired_reason"] = expiredReason
		info.Source = "~/.codex/auth.json (" + expiredReason + ")"
	}
	if info.Plan == "promax" {
		info.Plan = "ChatGPT Pro Max (promax)"
	}
	return info
}

func detectGrok(home string) AuthInfo {
	auth := readJSONMap(filepath.Join(home, ".grok", "auth.json"))
	if auth == nil {
		return AuthInfo{}
	}
	keys := make([]string, 0, len(auth))
	for key, raw := range auth {
		if strings.HasPrefix(key, "https://auth.x.ai") {
			keys = append(keys, key)
			continue
		}
		// Newer grok builds store the session under keys such as
		// "cursor::session" (OIDC issued by cursor.com) instead of the old
		// https://auth.x.ai key prefix. Accept any auth-shaped session entry.
		if m, ok := raw.(map[string]any); ok {
			for _, field := range []string{"key", "refresh_token", "auth_mode", "expires_at"} {
				if strField(m, field) != "" {
					keys = append(keys, key)
					break
				}
			}
		}
	}
	sort.Strings(keys)
	now := time.Now()
	var expiredFallback AuthInfo
	for _, key := range keys {
		m, _ := auth[key].(map[string]any)
		if m == nil {
			continue
		}
		email := strField(m, "email")
		team := strField(m, "team_name")
		role := strField(m, "team_role")
		principal := strField(m, "principal_type")
		info := AuthInfo{Configured: true, Source: "~/.grok/auth.json", Email: email, Account: firstNonEmpty(email, principal),
			Org: team, Plan: "xAI", AuthMode: strField(m, "auth_mode"), Tier: role,
			Detail: map[string]string{}}
		if team != "" {
			info.Detail["team"] = team
		}
		if role != "" {
			info.Detail["team_role"] = role
		}
		expiredReason := ""
		if exp := strField(m, "expires_at"); exp != "" {
			info.Detail["expires_at"] = exp
			if t, ok := parseAuthTime(exp); ok && !t.After(now) {
				expiredReason = "OAuth token expired"
			}
		}
		if tokenKey := strField(m, "key"); tokenKey != "" {
			if claims := jwtClaims(tokenKey); claims != nil {
				if exp, ok := jwtExpiry(claims); ok {
					info.Detail["token_expires_at"] = exp.UTC().Format(time.RFC3339)
					if !exp.After(now) && expiredReason == "" {
						expiredReason = "JWT expired"
					}
				}
			}
		}
		if expiredReason != "" {
			info.Configured = false
			info.Detail["expired"] = "true"
			info.Detail["expired_reason"] = expiredReason
			info.Source = "~/.grok/auth.json (" + expiredReason + ")"
			if expiredFallback.Source == "" {
				expiredFallback = info
			}
			continue
		}
		return info
	}
	if expiredFallback.Source != "" {
		return expiredFallback
	}
	return AuthInfo{Configured: false, Source: "~/.grok/auth.json"}
}

func detectPi(home string, getenv func(string) string) AuthInfo {
	auth := readJSONMap(filepath.Join(home, ".pi", "agent", "auth.json"))
	models := readJSONMap(filepath.Join(home, ".pi", "agent", "models.json"))
	info := AuthInfo{Source: "~/.pi/agent"}
	var providers []string
	if auth != nil {
		for k, v := range auth {
			if v != nil {
				providers = append(providers, k)
			}
		}
	}
	if models != nil {
		if provs, ok := models["providers"].(map[string]any); ok {
			for k := range provs {
				found := false
				for _, p := range providers {
					if p == k {
						found = true
						break
					}
				}
				if !found {
					providers = append(providers, k)
				}
			}
		}
	}
	info.Detail = map[string]string{}
	if len(providers) > 0 {
		info.Detail["providers"] = strings.Join(providers, ",")
	}
	// Pi can use plain provider env keys as credentials too.
	for _, envName := range []string{"DEEPSEEK_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "OPENROUTER_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY"} {
		if strings.TrimSpace(getenv(envName)) != "" {
			info.Configured = true
			info.Source = "env " + envName
			info.AuthMode = "api_key"
			if len(providers) == 0 {
				info.Detail["providers"] = strings.ToLower(strings.TrimSuffix(envName, "_API_KEY"))
			}
		}
	}
	if auth != nil && len(auth) > 0 {
		for _, v := range auth {
			if v != nil {
				info.Configured = true
				info.Source = "~/.pi/agent/auth.json"
				info.AuthMode = "oauth_or_key"
			}
		}
	}
	if !info.Configured {
		if data, err := os.ReadFile(filepath.Join(home, ".deepseek.key")); err == nil && strings.TrimSpace(string(data)) != "" {
			info.Configured = true
			info.Source = "~/.deepseek.key"
			info.AuthMode = "api_key"
			info.Plan = "deepseek"
			info.Detail["deepseek_key"] = "present"
		}
	}
	if info.Configured {
		if info.Account == "" {
			info.Account = info.Source
		}
		if info.Plan == "" && len(providers) > 0 {
			info.Plan = strings.Join(providers, ",")
		}
	}
	return info
}

func detectCursor(home string) AuthInfo {
	cli := readJSONMap(filepath.Join(home, ".cursor", "cli-config.json"))
	state := readJSONMap(filepath.Join(home, ".cursor", "agent-cli-state.json"))
	if cli == nil && state == nil {
		return AuthInfo{}
	}
	info := AuthInfo{Configured: state != nil || cli != nil, Source: "~/.cursor", AuthMode: "oauth", Plan: "Cursor"}
	if cli != nil {
		info.Detail = map[string]string{}
		if mode := strField(cli, "approvalMode"); mode != "" {
			info.Detail["approval_mode"] = mode
		}
	}
	if state != nil {
		if ids, ok := state["workerIdsByDisplayName"].(map[string]any); ok && len(ids) > 0 {
			info.Detail = map[string]string{"workers": "configured"}
		}
	}
	info.Account = "Cursor account"
	return info
}

func detectGoose(home string) AuthInfo {
	dir := filepath.Join(home, ".config", "goose")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return AuthInfo{}
	}
	info := AuthInfo{Source: "~/.config/goose", Detail: map[string]string{}}
	var providers []string
	for _, e := range entries {
		name := strings.ToLower(e.Name())
		if strings.Contains(name, "oauth") || strings.Contains(name, "codex") || strings.Contains(name, "gemini") || strings.Contains(name, "openai") || strings.Contains(name, "anthropic") {
			if e.IsDir() {
				providers = append(providers, e.Name())
			}
		}
	}
	if len(providers) > 0 {
		info.Configured = true
		info.AuthMode = "oauth_or_config"
		info.Plan = strings.Join(providers, ",")
		info.Detail["providers"] = info.Plan
		info.Account = "goose config"
	}
	return info
}

func localModelBase(getenv func(string) string) string {
	base := strings.TrimSpace(getenv("OLLAMA_BASE_URL"))
	if base == "" {
		base = strings.TrimSpace(getenv("OLLAMA_HOST"))
	}
	if base == "" {
		base = "http://127.0.0.1:11434"
	}
	if !strings.Contains(base, "://") {
		base = "http://" + base
	}
	base = strings.TrimRight(base, "/")
	base = strings.TrimSuffix(base, "/v1")
	return base
}

// detectOllama treats a reachable Ollama server with at least one local model
// as usable local-model capacity; a present binary alone is not enough.
func detectOllama(getenv func(string) string) AuthInfo {
	base := localModelBase(getenv)
	info := AuthInfo{Source: "ollama " + base, AuthMode: "local", Plan: "local-model",
		Detail: map[string]string{"base_url": base}}
	client := &http.Client{Timeout: 700 * time.Millisecond}
	resp, err := client.Get(base + "/api/tags")
	if err != nil {
		info.Detail["unreachable"] = "true"
		info.Source = "ollama " + base + " (server unreachable)"
		return info
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		info.Detail["unreachable"] = "true"
		info.Source = fmt.Sprintf("ollama %s (HTTP %d)", base, resp.StatusCode)
		return info
	}
	var payload struct {
		Models []struct {
			Name  string `json:"name"`
			Model string `json:"model"`
		} `json:"models"`
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = json.Unmarshal(data, &payload)
	var names []string
	seen := map[string]bool{}
	for _, m := range payload.Models {
		name := firstNonEmpty(m.Name, m.Model)
		if name != "" && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		info.Detail["empty"] = "true"
		info.Source = "ollama " + base + " (no models pulled)"
		return info
	}
	model := firstNonEmpty(getenv("OLLAMA_MODEL"), getenv("LOCAL_MODEL"), names[0])
	info.Configured = true
	info.Account = model
	info.Detail["model"] = model
	info.Detail["models"] = strings.Join(names, ",")
	return info
}

func detectDeepSeek(home string, getenv func(string) string) AuthInfo {
	if strings.TrimSpace(getenv("DEEPSEEK_API_KEY")) != "" {
		return AuthInfo{Configured: true, Source: "env DEEPSEEK_API_KEY", AuthMode: "api_key", Plan: "DeepSeek API", Account: "env"}
	}
	path := filepath.Join(home, ".deepseek.key")
	if data, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(data)) != "" {
		return AuthInfo{Configured: true, Source: "~/.deepseek.key", AuthMode: "api_key", Plan: "DeepSeek API", Account: "key file"}
	}
	return AuthInfo{}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// Detect scans the local machine for every known tool, its version/auth state.
func Detect(home string, getenv func(string) string, lookpath func(string) (string, error)) map[string]ToolState {
	if getenv == nil {
		getenv = os.Getenv
	}
	if lookpath == nil {
		lookpath = exec.LookPath
	}
	out := map[string]ToolState{}
	now := time.Now()
	for _, spec := range Specs() {
		st := ToolState{ID: spec.ID, Label: spec.Label, Kind: spec.Kind, Roles: spec.Roles, CostTier: spec.CostTier,
			InstallCmd: spec.InstallCmd, UpgradeCmd: spec.UpgradeCmd, LoginHint: spec.LoginHint, CheckedAt: now}
		switch spec.Kind {
		case "app":
			if spec.AppPath != "" {
				if _, err := os.Stat(spec.AppPath); err == nil {
					st.Present = true
					st.Path = spec.AppPath
					st.Auth = AuthInfo{Configured: true, Source: "app bundle", Plan: spec.Label}
					st.Health = "app"
				}
			}
		case "api":
			auth := detectDeepSeek(home, getenv)
			st.Auth = auth
			st.Present = auth.Configured
			st.Health = "ready"
			if !st.Present {
				st.Health = "missing"
			}
		default:
			var verErr error
			path, err := lookpath(spec.Binary)
			if err != nil || path == "" {
				// also probe ~/.local/bin and /opt/homebrew/bin for non-login shells
				for _, dir := range []string{filepath.Join(home, ".local", "bin"), "/opt/homebrew/bin", "/usr/local/bin"} {
					cand := filepath.Join(dir, spec.Binary)
					if fi, e := os.Stat(cand); e == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
						path, err = cand, nil
						break
					}
				}
			}
			if err == nil && path != "" {
				st.Present = true
				st.Path = path
				if len(spec.VersionArgs) > 0 {
					ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
					cmd := exec.CommandContext(ctx, path, spec.VersionArgs...)
					cmd.Env = append(os.Environ(), "NO_COLOR=1")
					b, e := cmd.CombinedOutput()
					verErr = e
					cancel()
					st.Version = sanitizeVersion(string(b))
				}
			}
			unreachable := false
			broken := false
			switch spec.ID {
			case "claude":
				st.Auth = detectClaude(home)
			case "codex":
				st.Auth = detectCodex(home, getenv)
			case "grok":
				st.Auth = detectGrok(home)
			case "pi":
				st.Auth = detectPi(home, getenv)
			case "cursor-agent":
				st.Auth = detectCursor(home)
			case "goose":
				st.Auth = detectGoose(home)
			case "aichat":
				if _, e := os.Stat(filepath.Join(home, ".config", "aichat")); e == nil {
					st.Auth = AuthInfo{Configured: true, Source: "~/.config/aichat", AuthMode: "config"}
				}
			case "ollama":
				st.Auth = detectOllama(getenv)
				if st.Auth.Detail["unreachable"] == "true" || st.Auth.Detail["empty"] == "true" {
					unreachable = true
					st.Notes = st.Auth.Source
				} else if m := st.Auth.Detail["model"]; m != "" {
					st.Notes = "local model " + m
				}
			case "opencode", "gemini", "aider":
				for _, env := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "OPENROUTER_API_KEY"} {
					if strings.TrimSpace(getenv(env)) != "" {
						st.Auth = AuthInfo{Configured: true, Source: "env " + env, AuthMode: "api_key"}
						break
					}
				}
			}
			if st.Auth.Detail == nil {
				st.Auth.Detail = map[string]string{}
			}
			switch spec.ID {
			case "claude":
				if st.Present && st.Auth.Configured && st.Path != "" {
					if loggedIn, ok := claudeLoggedIn(st.Path); ok && !loggedIn {
						st.Auth.Configured = false
						st.Auth.Detail["cli_login"] = "not_logged_in"
						st.Auth.Source = "claude auth status: not logged in"
						st.Notes = "Claude CLI has no active login (metadata oauthAccount alone is stale); run claude auth login"
					}
				}
			case "codex":
				if !st.Auth.Configured && st.Auth.Detail["expired"] == "true" {
					st.Notes = "Codex OAuth/JWT credentials are expired (" + firstNonEmpty(st.Auth.Detail["expired_reason"], "token expired") + "); run codex login"
				} else if st.Auth.Detail["id_token_expired"] == "true" {
					st.Notes = "Codex id_token is expired but access_token is still valid"
				}
			case "grok":
				if !st.Auth.Configured && st.Auth.Detail["expired"] == "true" {
					st.Notes = "Grok OAuth/JWT credentials are expired (" + firstNonEmpty(st.Auth.Detail["expired_reason"], "token expired") + "); run grok --oauth"
				}
				if st.Auth.Configured && !hostReachable("api.x.ai:443", 2*time.Second) {
					unreachable = true
					st.Auth.Detail["reachable"] = "false"
					st.Notes = "api.x.ai unreachable from this host (DNS/network); not routed"
				}
			case "goose":
				if st.Present && verErr != nil {
					broken = true
					st.Notes = "goose CLI crashed during version probe (often log-dir permission denied); not routed"
				}
			case "pi":
				if st.Auth.Configured {
					direct := hostReachable("api.deepseek.com:443", 2*time.Second)
					gateway := hostReachable("127.0.0.1:8484", 1*time.Second)
					switch {
					case direct:
						st.Auth.Detail["route"] = "direct-api.deepseek.com"
					case gateway:
						st.Auth.Detail["route"] = "gateway-127.0.0.1:8484"
						st.Notes = "direct api.deepseek.com unreachable; pi runs via local gateway"
					default:
						unreachable = true
						st.Auth.Detail["reachable"] = "false"
						st.Notes = "neither api.deepseek.com nor local gateway 127.0.0.1:8484 reachable"
					}
				}
			}
			st.Runnable = len(spec.RunArgs) > 0 && st.Present && st.Auth.Configured && !unreachable && !broken
			switch {
			case !st.Present:
				st.Health = "missing"
			case st.Kind == "cli" && len(spec.RunArgs) > 0 && !st.Auth.Configured:
				st.Health = "needs_login"
			case broken:
				st.Health = "error"
			case unreachable:
				st.Health = "unreachable"
			case len(spec.RunArgs) == 0:
				st.Health = "indexed"
			default:
				st.Health = "ready"
			}
			if st.Path == "" && st.Present {
				st.Path = spec.Binary
			}
		}
		if st.Roles == nil {
			st.Roles = map[string]float64{}
		}
		out[spec.ID] = st
	}
	return out
}
