package capabilities

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func makeCredJWT(claims map[string]any) string {
	b, _ := json.Marshal(claims)
	return "eyJhbGciOiJub25lIn0." + base64URLForTest(b) + "."
}

func base64URLForTest(b []byte) string {
	const enc = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	var out strings.Builder
	for i := 0; i < len(b); i += 3 {
		var n uint32
		rem := len(b) - i
		n = uint32(b[i]) << 16
		if rem > 1 {
			n |= uint32(b[i+1]) << 8
		}
		if rem > 2 {
			n |= uint32(b[i+2])
		}
		out.WriteByte(enc[(n>>18)&63])
		out.WriteByte(enc[(n>>12)&63])
		if rem > 1 {
			out.WriteByte(enc[(n>>6)&63])
		}
		if rem > 2 {
			out.WriteByte(enc[n&63])
		}
	}
	return out.String()
}

func TestDetectGrokRejectsExpiredOAuthAndJWT(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".grok"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeAuth := func(m map[string]any) {
		b, _ := json.Marshal(map[string]any{"https://auth.x.ai::primary": m})
		if err := os.WriteFile(filepath.Join(home, ".grok", "auth.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeAuth(map[string]any{
		"auth_mode": "oidc", "email": "g@example.com", "team_name": "Team", "team_role": "ADMIN",
		"expires_at": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
	})
	info := detectGrok(home)
	if info.Configured || info.Detail["expired"] != "true" || info.Plan != "xAI" {
		t.Fatalf("expired grok OAuth token must not be configured: %+v", info)
	}
	// Expired JWT key with no expires_at field.
	writeAuth(map[string]any{
		"auth_mode": "oidc", "email": "g@example.com",
		"key": makeCredJWT(map[string]any{"exp": time.Now().Add(-time.Hour).Unix()}),
	})
	if info := detectGrok(home); info.Configured || info.Detail["expired"] != "true" {
		t.Fatalf("expired grok JWT must be rejected: %+v", info)
	}
	// Fresh token remains usable.
	writeAuth(map[string]any{
		"auth_mode": "oidc", "email": "g@example.com",
		"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		"key":        makeCredJWT(map[string]any{"exp": time.Now().Add(time.Hour).Unix()}),
	})
	if info := detectGrok(home); !info.Configured || info.Detail["expired"] != "" {
		t.Fatalf("fresh grok token should be configured: %+v", info)
	}
}

func TestDetectGrokAcceptsCursorSessionKey(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".grok"), 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"cursor::session": map[string]any{
		"auth_mode": "oidc", "email": nil, "expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
		"key": makeCredJWT(map[string]any{"exp": time.Now().Add(24 * time.Hour).Unix()}),
	}})
	if err := os.WriteFile(filepath.Join(home, ".grok", "auth.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	info := detectGrok(home)
	if !info.Configured || info.Plan != "xAI" || info.Detail["expired"] == "true" {
		t.Fatalf("cursor::session grok auth should be accepted: %+v", info)
	}
}

func TestDetectCodexRejectsExpiredTokensAndSubscription(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeTokens := func(tokens map[string]any) {
		b, _ := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": tokens})
		if err := os.WriteFile(filepath.Join(home, ".codex", "auth.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	authClaim := func(until time.Time) map[string]any {
		return map[string]any{
			"chatgpt_plan_type":                 "promax",
			"organizations":                     []any{map[string]any{"title": "Personal"}},
			"chatgpt_subscription_active_until": until.UTC().Format(time.RFC3339),
		}
	}
	// Expired id_token with no access_token -> rejected.
	writeTokens(map[string]any{
		"id_token": makeCredJWT(map[string]any{
			"email": "c@example.com", "exp": time.Now().Add(-time.Hour).Unix(),
			"https://api.openai.com/auth": authClaim(time.Now().Add(24 * time.Hour)),
		}),
	})
	if info := detectCodex(home, func(string) string { return "" }); info.Configured || info.Detail["expired"] != "true" {
		t.Fatalf("expired codex id_token must be rejected: %+v", info)
	}
	// Expired access_token -> rejected even if id_token is valid.
	writeTokens(map[string]any{
		"id_token": makeCredJWT(map[string]any{
			"email": "c@example.com", "exp": time.Now().Add(time.Hour).Unix(),
			"https://api.openai.com/auth": authClaim(time.Now().Add(24 * time.Hour)),
		}),
		"access_token": makeCredJWT(map[string]any{"exp": time.Now().Add(-time.Hour).Unix()}),
	})
	if info := detectCodex(home, func(string) string { return "" }); info.Configured || info.Detail["expired"] != "true" {
		t.Fatalf("expired codex access_token must be rejected: %+v", info)
	}
	// Expired subscription -> rejected.
	writeTokens(map[string]any{
		"id_token": makeCredJWT(map[string]any{
			"email": "c@example.com", "exp": time.Now().Add(time.Hour).Unix(),
			"https://api.openai.com/auth": authClaim(time.Now().Add(-time.Hour)),
		}),
		"access_token": makeCredJWT(map[string]any{"exp": time.Now().Add(time.Hour).Unix()}),
	})
	if info := detectCodex(home, func(string) string { return "" }); info.Configured || info.Detail["expired"] != "true" {
		t.Fatalf("expired codex subscription must be rejected: %+v", info)
	}
	// Expired id_token but valid access_token + active subscription: still usable.
	writeTokens(map[string]any{
		"id_token": makeCredJWT(map[string]any{
			"email": "c@example.com", "exp": time.Now().Add(-time.Hour).Unix(),
			"https://api.openai.com/auth": authClaim(time.Now().Add(24 * time.Hour)),
		}),
		"access_token": makeCredJWT(map[string]any{"exp": time.Now().Add(time.Hour).Unix()}),
	})
	info := detectCodex(home, func(string) string { return "" })
	if !info.Configured || info.Detail["id_token_expired"] != "true" || info.Detail["access_token_expired"] == "true" {
		t.Fatalf("valid codex access_token should remain configured: %+v", info)
	}
}

func TestDetectCodexExpiredMarksToolNonRunnable(t *testing.T) {
	home := t.TempDir()
	binDir := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(binDir, "codex")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho codex 0.0.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": map[string]any{
		"id_token":     makeCredJWT(map[string]any{"email": "c@example.com", "exp": time.Now().Add(-time.Hour).Unix()}),
		"access_token": makeCredJWT(map[string]any{"exp": time.Now().Add(-time.Hour).Unix()}),
	}})
	if err := os.WriteFile(filepath.Join(home, ".codex", "auth.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	tools := Detect(home, func(string) string { return "" }, func(name string) (string, error) {
		if name == "codex" {
			return fake, nil
		}
		return "", os.ErrNotExist
	})
	ts := tools["codex"]
	if !ts.Present || ts.Auth.Configured || ts.Runnable || ts.Health != "needs_login" || !strings.Contains(ts.Notes, "expired") {
		t.Fatalf("expired codex must be non-runnable/needs_login: %+v", ts)
	}
}

func TestDetectExpiredPlansDemotedAndClearedAfterRelogin(t *testing.T) {
	now := time.Now()
	st := State{Plans: []Plan{{ID: "grok-xai", Tool: "grok", Status: StatusActive, OAuth: true, Priority: 9}}}
	st.Tools = map[string]ToolState{"grok": {ID: "grok", Label: "Grok", Kind: "cli", Present: true, Runnable: false,
		Health: "needs_login", Auth: AuthInfo{Configured: false, Detail: map[string]string{"expired": "true", "expired_reason": "OAuth token expired"}}}}
	SyncDetectedPlans(&st, now)
	if st.Plans[0].Failures == 0 || st.Plans[0].BackoffUntil == nil || !strings.Contains(strings.ToLower(st.Plans[0].LastError), "auth") {
		t.Fatalf("expired detection must demote plans: %+v", st.Plans[0])
	}
	if planUsable(st.Plans[0]) {
		t.Fatalf("expired plan must not be usable")
	}
	// Re-login: healthy detected tool clears the credential backoff.
	st.Tools["grok"] = ToolState{ID: "grok", Label: "Grok", Kind: "cli", Present: true, Runnable: true,
		Health: "ready", Auth: AuthInfo{Configured: true, AuthMode: "oauth", Source: "~/.grok/auth.json", Email: "g@example.com"}}
	SyncDetectedPlans(&st, now.Add(time.Minute))
	if !planUsable(st.Plans[0]) || st.Plans[0].BackoffUntil != nil || st.Plans[0].Failures != 0 {
		t.Fatalf("relogin should clear credential demotion: %+v", st.Plans[0])
	}
}

func TestRunRoleClassifiesNonzeroAuthPromptAndFailsOver(t *testing.T) {
	home := t.TempDir()
	writeScript := func(name, body string) string {
		p := filepath.Join(home, name)
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	claudePath := writeScript("fake-claude", "#!/bin/sh\necho 'Not logged in · Please run /login' >&2\nexit 1\n")
	grokPath := writeScript("fake-grok", "#!/bin/sh\necho 'grok ok'\nexit 0\n")
	now := time.Now()
	st := baseState(now)
	for id, p := range map[string]string{"claude": claudePath, "grok": grokPath} {
		ts := st.Tools[id]
		ts.Path = p
		st.Tools[id] = ts
	}
	res, err := RunRole(context.Background(), home, &st, "reviewer", "hello", 5*time.Second)
	if err != nil {
		t.Fatalf("failover run failed: %v", err)
	}
	if res.Tool != "grok" || res.Attempts != 2 || !strings.Contains(res.Output, "grok ok") {
		t.Fatalf("expected failover to grok after nonzero auth prompt, got %+v", res)
	}
	ts := st.Tools["claude"]
	if ts.Runnable || ts.Auth.Configured || ts.Health != "needs_login" || ts.Auth.Detail["cli_login"] != "not_logged_in" {
		t.Fatalf("claude must be marked non-runnable after nonzero auth failure: %+v", ts)
	}
	for _, p := range st.Plans {
		if p.Tool == "claude" {
			if p.Failures == 0 || p.BackoffUntil == nil || !strings.Contains(strings.ToLower(p.LastError), "auth") {
				t.Fatalf("claude plan must be demoted after auth failure: %+v", p)
			}
			if planUsable(p) {
				t.Fatalf("claude plan must be non-runnable after auth failure: %+v", p)
			}
		}
	}
	dec := Decide(st, "reviewer")
	if dec.Chosen == nil || dec.Chosen.Tool != "grok" {
		t.Fatalf("routing must not repeatedly select unauthenticated claude: %+v", dec.Chosen)
	}
	// A second run must go straight to grok (no repeated claude attempt).
	res2, err := RunRole(context.Background(), home, &st, "reviewer", "again", 5*time.Second)
	if err != nil || res2.Tool != "grok" || res2.Attempts != 1 {
		t.Fatalf("second run should select grok once: res=%+v err=%v", res2, err)
	}
}
