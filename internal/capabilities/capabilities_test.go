package capabilities

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDetectClaudeOAuthPlan(t *testing.T) {
	home := t.TempDir()
	cfg := map[string]any{"oauthAccount": map[string]any{
		"emailAddress": "test@example.com", "planDisplayName": "Ultra", "organizationName": "Org",
		"organizationRateLimitTier": "default_claude_max_20x", "organizationType": "claude_max", "billingType": "stripe_subscription",
	}}
	b, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	look := func(name string) (string, error) {
		if name == "claude" {
			return "/tmp/fake-claude", nil
		}
		return "", os.ErrNotExist
	}
	tools := Detect(home, func(string) string { return "" }, look)
	ts := tools["claude"]
	if !ts.Present || !ts.Auth.Configured || ts.Auth.Plan != "Ultra" || ts.Auth.Email != "test@example.com" {
		t.Fatalf("claude auth not detected: %+v", ts)
	}
	if !ts.Runnable || ts.Health != "ready" {
		t.Fatalf("claude should be runnable/ready: %+v", ts)
	}
}

func makeJWT(claims map[string]any) string {
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	c, _ := json.Marshal(claims)
	return h + "." + base64.RawURLEncoding.EncodeToString(c) + "."
}

func TestDetectPiDeepSeekKeyFile(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".deepseek.key"), []byte("sk-test-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	info := detectPi(home, func(string) string { return "" })
	if !info.Configured || info.AuthMode != "api_key" || info.Plan != "deepseek" || info.Source != "~/.deepseek.key" {
		t.Fatalf("pi deepseek key not detected: %+v", info)
	}
}

func TestDetectCodexJWTPlan(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	auth := map[string]any{"auth_mode": "chatgpt", "tokens": map[string]any{
		"id_token": makeJWT(map[string]any{"email": "c@example.com", "https://api.openai.com/auth": map[string]any{
			"chatgpt_plan_type": "promax", "organizations": []any{map[string]any{"title": "Personal"}},
		}}),
	}}
	b, _ := json.Marshal(auth)
	if err := os.WriteFile(filepath.Join(home, ".codex", "auth.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	info := detectCodex(home, func(string) string { return "" })
	if !info.Configured || info.Email != "c@example.com" || !strings.Contains(info.Plan, "promax") || info.Org != "Personal" {
		t.Fatalf("codex auth mismatch: %+v", info)
	}
}

func baseState(now time.Time) State {
	st := State{Version: StateVersion, Host: "mac1", Updated: now, Tools: map[string]ToolState{},
		Plans: DefaultPlans(now), Peers: map[string]PeerState{}}
	add := func(id string, runnable bool, auth bool) {
		st.Tools[id] = ToolState{ID: id, Label: id, Kind: "cli", Present: true, Runnable: runnable,
			Auth: AuthInfo{Configured: auth, Plan: "AuthPlan", AuthMode: "oauth"}, Health: "ready",
			Roles: Specs()[0].Roles, CheckedAt: now}
		// set proper roles from spec
		for _, sp := range Specs() {
			if sp.ID == id {
				st.Tools[id] = ToolState{ID: id, Label: sp.Label, Kind: "cli", Present: true, Runnable: runnable,
					Auth: AuthInfo{Configured: auth, Plan: "AuthPlan", AuthMode: "oauth"}, Health: "ready", Roles: sp.Roles, CostTier: sp.CostTier, Path: "/bin/true", CheckedAt: now}
			}
		}
	}
	add("claude", true, true)
	add("codex", true, true)
	add("grok", true, true)
	add("pi", true, true)
	add("cursor-agent", true, true)
	return st
}

func TestRoutingRespectsPlansAndUsage(t *testing.T) {
	now := time.Now()
	st := baseState(now)
	dec := Decide(st, "reviewer")
	if dec.Chosen == nil || dec.Chosen.Tool != "claude" {
		t.Fatalf("reviewer should pick active claude, got %+v", dec.Chosen)
	}
	// Mark claude exhausted: next best active reviewer should be grok (codex is waiting seeded, cursor overage).
	for i := range st.Plans {
		if st.Plans[i].Tool == "claude" {
			st.Plans[i].Status = StatusExhausted
		}
	}
	dec = Decide(st, "reviewer")
	if dec.Chosen == nil || dec.Chosen.Tool != "grok" {
		t.Fatalf("reviewer should fall back to grok when claude exhausted, got %+v", dec.Chosen)
	}
	// Bulk role should favor cheap pi over claude when both active.
	for i := range st.Plans {
		if st.Plans[i].Tool == "claude" {
			st.Plans[i].Status = StatusActive
		}
	}
	decBulk := Decide(st, "bulk")
	if decBulk.Chosen == nil || decBulk.Chosen.Tool != "pi" {
		t.Fatalf("bulk should prefer cheap pi, got %+v", decBulk.Chosen)
	}
	// Usage limit: pi active with limit fully used becomes unusable -> falls to next valid.
	for i := range st.Plans {
		if st.Plans[i].Tool == "pi" {
			st.Plans[i].Limit = 10
			st.Plans[i].Used = 10
		}
	}
	decBulk = Decide(st, "bulk")
	if decBulk.Chosen == nil || decBulk.Chosen.Tool == "pi" {
		t.Fatalf("fully used pi should not be chosen, got %+v", decBulk.Chosen)
	}
	// If only overage candidate remains, it is chosen as last resort.
	st.Tools = map[string]ToolState{"cursor-agent": st.Tools["cursor-agent"]}
	st.Plans = DefaultPlans(now)
	dec = Decide(st, "coder")
	if dec.Chosen == nil || dec.Chosen.Tool != "cursor-agent" {
		t.Fatalf("overage fallback should pick cursor-agent, got %+v", dec.Chosen)
	}
}

func TestBlackboardAssignsPeersAndSelfAuditFirst(t *testing.T) {
	now := time.Now()
	st := baseState(now)
	st.Peers["mac2"] = PeerState{Host: "mac2", ScannedAt: now, Tools: map[string]ToolState{
		"codex": {ID: "codex", Label: "Codex CLI", Kind: "cli", Present: true, Runnable: true, Health: "ready",
			Auth: AuthInfo{Configured: true, AuthMode: "oauth", Plan: "ChatGPT Pro Max"}, Roles: map[string]float64{"reviewer": 0.99, "adversarial": 0.99, "coder": 0.99}, CostTier: "subscription", Path: "/bin/true"},
	}, Plans: []Plan{{ID: "chatgpt-500", Tool: "codex", PlanName: "ChatGPT Pro Max", Status: StatusActive, Priority: 10}}}
	bb := DefaultBlackboard(now)
	if len(bb.WIPs) == 0 || bb.WIPs[0].ID != "cairn-swarm-self-audit" {
		t.Fatalf("first WIP should be cairn-swarm-self-audit, got %+v", bb.WIPs[0].ID)
	}
	AssignBlackboard(st, &bb)
	// The iPhone matrix WIP is mac2-hosted and should be assigned to peer codex.
	foundMac2 := false
	for _, w := range bb.WIPs {
		for _, s := range w.Subtasks {
			if s.AssignedHost == "mac2" && s.AssignedTool == "codex" {
				foundMac2 = true
			}
		}
	}
	if !foundMac2 {
		t.Fatalf("expected mac2 WIP assigned to peer codex; got %s", FormatBlackboard(bb))
	}
	// Worker name mapping for Cairn supported tools.
	if WorkerNameForCandidate(Candidate{Tool: "claude", PlanID: "claude-code"}) != "claude-code" {
		t.Fatalf("worker mapping failed")
	}
	if WorkerKind("grok") != "grok" {
		t.Fatalf("grok should map to the grok Cairn worker, got %q", WorkerKind("grok"))
	}
	if WorkerKind("ollama") != "local" || WorkerKind("local-llm") != "local" {
		t.Fatalf("local-model capabilities should map to the local worker")
	}
}

func TestRenderDispatchUsesDynamicPlansAndHome(t *testing.T) {
	now := time.Now()
	st := baseState(now)
	workers, skipped := PlanDispatch(st)
	if len(workers) == 0 {
		t.Fatalf("expected workers")
	}
	for _, w := range workers {
		if w.Tool == "codex" || w.Tool == "cursor-agent" {
			t.Fatalf("waiting/overage tool should not be routed: %+v", w)
		}
	}
	if len(skipped) == 0 {
		t.Fatalf("expected skipped waiting/overage candidates")
	}
	yaml := RenderDispatchYAML(st, "http://127.0.0.1:8099", "/Users/other", workers, skipped)
	if !strings.Contains(yaml, "execution: local") || !strings.Contains(yaml, "PI_CODING_AGENT_DIR: \"/Users/other/.unreal-agent/cairn/pi\"") {
		t.Fatalf("dispatch yaml missing local/home config:\n%s", yaml)
	}
	if !strings.Contains(yaml, "type: \"claudecode\"") {
		t.Fatalf("dispatch yaml missing claudecode worker:\n%s", yaml)
	}
}

func TestUpsertPlanAndDiagnostics(t *testing.T) {
	st := State{Plans: DefaultPlans(time.Now())}
	capabilities := Plan{ID: "claude-second", Tool: "claude", PlanName: "Team", Status: StatusWaiting, OAuth: true, Account: "team@example.com"}
	UpsertPlan(&st, capabilities)
	if len(st.Plans) < 8 {
		t.Fatalf("second subscription not added")
	}
	UpsertPlan(&st, Plan{ID: "claude-code", Status: StatusActive, Used: 3, Limit: 100, Unit: "requests", Notes: "reset today"})
	if !strings.Contains(FormatPlans(st), "3/100 requests") {
		t.Fatalf("plan usage not rendered: %s", FormatPlans(st))
	}
	if !RemovePlan(&st, "claude-second") {
		t.Fatalf("remove plan failed")
	}
	if got := maskEmail("jarettrsdunn@gmail.com"); got != "j***@gmail.com" {
		t.Fatalf("maskEmail=%q", got)
	}
}

func TestClaudeAuthStatusOverridesStaleMetadata(t *testing.T) {
	home := t.TempDir()
	binDir := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(binDir, "claude")
	script := "#!/bin/sh\nprintf '{\"loggedIn\": false, \"authMethod\": \"none\"}\\n'\nexit 1\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := []byte(`{"oauthAccount":{"emailAddress":"x@example.com","planDisplayName":"Ultra"}}`)
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	tools := Detect(home, func(string) string { return "" }, func(name string) (string, error) {
		if name == "claude" {
			return fake, nil
		}
		return "", os.ErrNotExist
	})
	ts := tools["claude"]
	if !ts.Present || ts.Runnable || ts.Health != "needs_login" || ts.Auth.Configured {
		t.Fatalf("logged-out claude must not be runnable: %+v", ts)
	}
}

func TestDecideSkipsNonActivePlansAndHonorsReset(t *testing.T) {
	now := time.Now()
	st := baseState(now)
	// Make claude waiting; grok should be chosen for reviewer, never waiting claude.
	for i := range st.Plans {
		if st.Plans[i].Tool == "claude" {
			st.Plans[i].Status = StatusWaiting
		}
	}
	if d := Decide(st, "reviewer"); d.Chosen == nil || d.Chosen.Tool == "claude" {
		t.Fatalf("waiting claude must not be chosen: %+v", d.Chosen)
	}
	// Exhausted plan with expired reset window becomes active again.
	past := now.Add(-time.Hour)
	for i := range st.Plans {
		if st.Plans[i].Tool == "claude" {
			st.Plans[i].Status = StatusExhausted
			st.Plans[i].Used = 10
			st.Plans[i].Limit = 10
			st.Plans[i].ResetAt = &past
		}
	}
	if d := Decide(st, "reviewer"); d.Chosen == nil || d.Chosen.Tool != "claude" || d.Chosen.PlanState != StatusActive {
		t.Fatalf("expired reset should restore claude active: %+v", d.Chosen)
	}
	// Waiting/exhausted/paused-only pool yields no decision.
	st.Tools = map[string]ToolState{"cursor-agent": st.Tools["cursor-agent"]}
	for i := range st.Plans {
		if st.Plans[i].Tool == "cursor-agent" {
			st.Plans[i].Status = StatusPaused
		}
	}
	if d := Decide(st, "coder"); d.Chosen != nil && d.Chosen.PlanState != StatusOverage && d.Chosen.PlanState != StatusActive {
		t.Fatalf("paused plan must never be chosen: %+v", d.Chosen)
	}
}

func TestSyncDetectedPlansMultiSubscription(t *testing.T) {
	now := time.Now()
	st := State{Plans: []Plan{
		{ID: "claude-a", Tool: "claude", Account: "a@example.com", Status: StatusWaiting, Priority: 5},
		{ID: "claude-b", Tool: "claude", Account: "b@example.com", Status: StatusWaiting, Priority: 3},
	}}
	st.Tools = map[string]ToolState{"claude": {ID: "claude", Label: "Claude Code", Kind: "cli", Present: true,
		Auth: AuthInfo{Configured: true, Email: "b@example.com", Plan: "Ultra", AuthMode: "oauth", Source: "~/.claude.json"}}}
	SyncDetectedPlans(&st, now)
	if st.Plans[0].Account != "a@example.com" || st.Plans[0].Status != StatusWaiting {
		t.Fatalf("unrelated subscription overwritten: %+v", st.Plans[0])
	}
	if st.Plans[1].PlanName != "Ultra" || st.Plans[1].Status != StatusWaiting {
		t.Fatalf("matching subscription not synced: %+v", st.Plans[1])
	}
}

func TestAssignBlackboardStrictHostAndClaimableWorkers(t *testing.T) {
	now := time.Now()
	st := baseState(now)
	// Peer only has goose (not a Cairn-claimable worker). mac2-only WIP must stay UNASSIGNED.
	st.Peers["mac2"] = PeerState{Host: "mac2", ScannedAt: now, Tools: map[string]ToolState{
		"goose": {ID: "goose", Label: "Goose", Kind: "cli", Present: true, Runnable: true, Health: "ready", Auth: AuthInfo{Configured: true}, Roles: Specs()[0].Roles},
	}}
	bb := DefaultBlackboard(now)
	AssignBlackboard(st, &bb)
	for _, w := range bb.WIPs {
		if w.ID != "iphone-matrix" {
			continue
		}
		for _, sub := range w.Subtasks {
			if sub.AssignedTool != "" || sub.AssignedHost != "" {
				t.Fatalf("mac2-only subtask must not be assigned without a claimable mac2 worker: %+v", sub)
			}
		}
	}
}

func TestMultiSubscriptionCandidatesAndFreshFallback(t *testing.T) {
	now := time.Now()
	st := baseState(now)
	// Add two explicit claude subscriptions: one nearly used up, one fresh.
	st.Plans = append(st.Plans,
		Plan{ID: "claude-a", Tool: "claude", PlanName: "Ultra A", Status: StatusActive, Priority: 10, Used: 9, Limit: 10, Unit: "requests"},
		Plan{ID: "claude-b", Tool: "claude", PlanName: "Ultra B", Status: StatusActive, Priority: 5, Used: 0, Limit: 10, Unit: "requests"},
	)
	cands := ScoreCandidates(st, "reviewer")
	seen := map[string]bool{}
	for _, c := range cands {
		if c.Tool == "claude" {
			seen[c.PlanID] = true
		}
	}
	if !seen["claude-a"] || !seen["claude-b"] {
		t.Fatalf("expected candidate per subscription, got %+v", seen)
	}
	// Fresh claude-b should outrank nearly exhausted claude-a and be chosen.
	dec := Decide(st, "reviewer")
	if dec.Chosen == nil || dec.Chosen.PlanID != "claude-b" {
		t.Fatalf("reviewer should pick fresh subscription claude-b, got %+v", dec.Chosen)
	}
}

func TestNormalizeResetsConsumesResetAndLimitDemotes(t *testing.T) {
	home := t.TempDir()
	now := time.Now()
	past := now.Add(-time.Minute)
	st := State{Plans: []Plan{{ID: "p1", Tool: "claude", Status: StatusExhausted, Used: 1, Limit: 1, ResetAt: &past, Overage: true}}}
	if !NormalizeResets(&st, now) {
		t.Fatalf("expected reset to change state")
	}
	p := st.Plans[0]
	if p.Used != 0 || p.Status != StatusActive || p.ResetAt != nil || p.Overage {
		t.Fatalf("reset not consumed correctly: %+v", p)
	}
	AppendUsage(home, &st, UsageEvent{PlanID: "p1", OK: true, Time: now})
	if st.Plans[0].Used != 1 || st.Plans[0].Status != StatusExhausted {
		t.Fatalf("usage limit must exhaust plan after reset consumption: %+v", st.Plans[0])
	}
}

func TestUpsertPlanCanClearFieldsAndPatchPreserves(t *testing.T) {
	reset := time.Now().Add(time.Hour)
	st := State{Plans: []Plan{{
		ID: "claude-a", Tool: "claude", Label: "Claude", PlanName: "Ultra", Account: "a@example.com",
		Status: StatusExhausted, OAuth: true, Priority: 10, Used: 10, Limit: 10, Unit: "requests",
		ResetAt: &reset, Overage: true, CostTier: "subscription", Notes: "old",
	}}}
	// Full upsert replaces the entry, allowing explicit zero/nil values to clear.
	UpsertPlan(&st, Plan{ID: "claude-a", Tool: "claude", Status: StatusActive})
	p := st.Plans[0]
	if p.Used != 0 || p.Limit != 0 || p.Priority != 0 || p.ResetAt != nil || p.Overage || p.Account != "" || p.PlanName != "" || p.Label != "" || p.Notes != "" || p.OAuth {
		t.Fatalf("UpsertPlan did not clear fields: %+v", p)
	}
	// Patch preserves omitted fields and can still explicitly clear zero/empty values.
	label := "Claude Label"
	UpsertPlanFields(&st, "claude-a", PlanPatch{Label: &label})
	if st.Plans[0].Label != label || st.Plans[0].Tool != "claude" {
		t.Fatalf("patch did not preserve/update expected fields: %+v", st.Plans[0])
	}
	limit := 10.0
	UpsertPlanFields(&st, "claude-a", PlanPatch{Limit: &limit})
	zero := 0.0
	prio := 0
	empty := ""
	var clearReset *time.Time
	UpsertPlanFields(&st, "claude-a", PlanPatch{Used: &zero, Limit: &zero, Priority: &prio, ResetAt: &clearReset, Account: &empty})
	p = st.Plans[0]
	if p.Used != 0 || p.Limit != 0 || p.Priority != 0 || p.ResetAt != nil || p.Account != "" || p.Label != label {
		t.Fatalf("explicit patch clear failed: %+v", p)
	}
}

func TestEffectiveStatusAndBestPlanHonorResetAt(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Minute)
	exhausted := Plan{ID: "claude-expired", Tool: "claude", Status: StatusExhausted, Used: 10, Limit: 10, Unit: "requests", Priority: 10, ResetAt: &past, Overage: true}
	if got := EffectiveStatus(exhausted); got != StatusActive {
		t.Fatalf("EffectiveStatus should apply elapsed ResetAt, got %q", got)
	}
	// Nearly-used active plan must lose to a fresh subscription with lower priority.
	nearlyUsed := Plan{ID: "claude-expired", Tool: "claude", Status: StatusActive, Priority: 10, Used: 9, Limit: 10, Unit: "requests", ResetAt: &past}
	fresh := Plan{ID: "claude-fresh", Tool: "claude", Status: StatusActive, Priority: 5, Used: 0, Limit: 10, Unit: "requests"}
	waitingReset := Plan{ID: "grok-wait", Tool: "grok", Status: StatusWaiting, ResetAt: &past, Priority: 1}
	st := State{Plans: []Plan{nearlyUsed, fresh, waitingReset}}
	// Reset clears nearlyUsed's usage to 0/10, so its higher priority beats
	// claude-fresh; without the reset it would lose on remaining usage.
	if best := BestPlan(st, "claude"); best == nil || best.ID != "claude-expired" {
		t.Fatalf("BestPlan should compare reset-effective plans and pick reset-restored claude-expired, got %+v", best)
	}
	if best := BestPlan(st, "grok"); best == nil || best.ID != "grok-wait" {
		t.Fatalf("BestPlan should return reset-restored waiting plan, got %+v", best)
	}
	formatted := FormatPlans(st)
	if !strings.Contains(formatted, "claude-expired") || !strings.Contains(formatted, "status=active") || !strings.Contains(formatted, "used=0/10") {
		t.Fatalf("FormatPlans should show reset-effective active status and cleared usage: %s", formatted)
	}
	// Candidate for expired reset should be runnable with cleared usage.
	base := baseState(now)
	base.Plans = []Plan{exhausted, fresh}
	cands := ScoreCandidates(base, "reviewer")
	foundExpired := false
	for _, c := range cands {
		if c.Tool != "claude" {
			continue
		}
		if c.PlanID == "claude-expired" {
			foundExpired = true
			if !c.Runnable || c.PlanState != StatusActive || c.Score <= 0 {
				t.Fatalf("expired reset candidate should be active/runnable/scored: %+v", c)
			}
		}
	}
	if !foundExpired {
		t.Fatalf("missing expired-reset candidate in %+v", cands)
	}
}

func TestCandidatesGateUnusablePlansAndHealth(t *testing.T) {
	now := time.Now()
	st := baseState(now)
	for i := range st.Plans {
		switch st.Plans[i].Tool {
		case "claude":
			st.Plans[i].Status = StatusPaused
		case "codex":
			st.Plans[i].Status = StatusWaiting
		case "grok":
			st.Plans[i].Status = StatusExhausted
		case "cursor-agent":
			st.Plans[i].Status = StatusPaused
		}
	}
	g := st.Tools["grok"]
	g.Health = "error"
	g.Runnable = true
	st.Tools["grok"] = g
	cands := ScoreCandidates(st, "reviewer")
	for _, c := range cands {
		if c.Tool == "pi" {
			continue
		}
		if c.Runnable || c.Score != 0 {
			t.Fatalf("unusable/health-bad candidate must not be runnable or scored: %+v", c)
		}
	}
	dec := Decide(st, "reviewer")
	if dec.Chosen == nil || dec.Chosen.Tool != "pi" {
		t.Fatalf("only healthy active pi should be chosen, got %+v", dec.Chosen)
	}
	for _, c := range dec.Ranked {
		if !c.Runnable && c.Score != 0 {
			t.Fatalf("ranked unusable candidate must score 0: %+v", c)
		}
	}
	// Paused-only pool must never be selected.
	onlyPaused := State{Tools: map[string]ToolState{"claude": st.Tools["claude"]},
		Plans: []Plan{{ID: "claude-paused", Tool: "claude", Status: StatusPaused}}}
	if dec := Decide(onlyPaused, "reviewer"); dec.Chosen != nil {
		t.Fatalf("paused-only pool should not be chosen, got %+v", dec.Chosen)
	}
}

func TestRunRolePersistsFailuresBackoffAndSameToolFallback(t *testing.T) {
	// Same-tool multi-subscription fallback: first claude subscription fails,
	// second claude subscription is tried next and succeeds before grok.
	home := t.TempDir()
	marker := filepath.Join(home, "claude-called")
	claudeScript := filepath.Join(home, "fake-claude.sh")
	script := "#!/bin/sh\nif [ ! -f \"" + marker + "\" ]; then\n  touch \"" + marker + "\"\n  echo temporary-failure\n  exit 1\nfi\necho OK-CLAUDE\n"
	if err := os.WriteFile(claudeScript, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	st := baseState(now)
	cl := st.Tools["claude"]
	cl.Path = claudeScript
	st.Tools["claude"] = cl
	for id := range st.Tools {
		if id != "claude" && id != "grok" {
			delete(st.Tools, id)
		}
	}
	st.Plans = []Plan{
		{ID: "claude-a", Tool: "claude", Status: StatusActive, Priority: 10},
		{ID: "claude-b", Tool: "claude", Status: StatusActive, Priority: 5},
		{ID: "grok-x", Tool: "grok", Status: StatusActive, Priority: 9},
	}
	res, err := RunRole(context.Background(), home, &st, "reviewer", "hello", 10*time.Second)
	if err != nil {
		t.Fatalf("RunRole fallback failed: %v", err)
	}
	if res.Tool != "claude" || res.PlanID != "claude-b" || res.Attempts != 2 || !strings.Contains(res.Output, "OK-CLAUDE") {
		t.Fatalf("expected same-tool claude-b fallback on attempt 2, got %+v", res)
	}
	saved, err := LoadState(home)
	if err != nil {
		t.Fatal(err)
	}
	var failedPlan, okPlan Plan
	for _, p := range saved.Plans {
		switch p.ID {
		case "claude-a":
			failedPlan = p
		case "claude-b":
			okPlan = p
		}
	}
	if failedPlan.Failures != 1 || failedPlan.BackoffUntil == nil || !failedPlan.BackoffUntil.After(time.Now()) || failedPlan.Used != 0 {
		t.Fatalf("failed same-tool plan usage/demotion not persisted: %+v", failedPlan)
	}
	if okPlan.Used != 1 || okPlan.Failures != 0 || okPlan.BackoffUntil != nil {
		t.Fatalf("successful fallback plan usage not persisted correctly: %+v", okPlan)
	}
	usageData, err := os.ReadFile(filepath.Join(home, ".unreal-agent", "capabilities_usage.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(usageData)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "\"ok\":false") || !strings.Contains(lines[1], "\"ok\":true") {
		t.Fatalf("expected failed then successful usage events, got %q", string(usageData))
	}

	// Backoff demotion: a failed plan is skipped on the next routing decision.
	home2 := t.TempDir()
	failScript := filepath.Join(home2, "fail-claude.sh")
	okScript := filepath.Join(home2, "ok-grok.sh")
	_ = os.WriteFile(failScript, []byte("#!/bin/sh\necho boom\nexit 1\n"), 0o755)
	_ = os.WriteFile(okScript, []byte("#!/bin/sh\necho OK-GROK\n"), 0o755)
	st2 := baseState(now)
	cl2 := st2.Tools["claude"]
	cl2.Path = failScript
	st2.Tools["claude"] = cl2
	gr2 := st2.Tools["grok"]
	gr2.Path = okScript
	st2.Tools["grok"] = gr2
	for id := range st2.Tools {
		if id != "claude" && id != "grok" {
			delete(st2.Tools, id)
		}
	}
	st2.Plans = []Plan{
		{ID: "claude-a", Tool: "claude", Status: StatusActive, Priority: 10},
		{ID: "grok-x", Tool: "grok", Status: StatusActive, Priority: 9},
	}
	res1, err := RunRole(context.Background(), home2, &st2, "reviewer", "hello", 10*time.Second)
	if err != nil || res1.Tool != "grok" || res1.Attempts != 2 {
		t.Fatalf("expected claude fail -> grok success, got %+v err=%v", res1, err)
	}
	res2, err := RunRole(context.Background(), home2, &st2, "reviewer", "hello2", 10*time.Second)
	if err != nil || res2.Tool != "grok" || res2.Attempts != 1 {
		t.Fatalf("backed-off claude should be skipped on next run, got %+v err=%v", res2, err)
	}
	var cp Plan
	for _, p := range st2.Plans {
		if p.ID == "claude-a" {
			cp = p
		}
	}
	if cp.Failures != 1 || cp.LastError == "" || cp.BackoffUntil == nil || cp.Used != 0 {
		t.Fatalf("failed plan backoff/error not maintained: %+v", cp)
	}

	// Nonzero-exit auth failure is classified and demotes the tool/plan.
	home3 := t.TempDir()
	authScript := filepath.Join(home3, "auth-fail.sh")
	_ = os.WriteFile(authScript, []byte("#!/bin/sh\necho 'Not logged in - Please run /login'\nexit 1\n"), 0o755)
	okGrok := filepath.Join(home3, "ok-grok.sh")
	_ = os.WriteFile(okGrok, []byte("#!/bin/sh\necho OK\n"), 0o755)
	st3 := baseState(now)
	cl3 := st3.Tools["claude"]
	cl3.Path = authScript
	st3.Tools["claude"] = cl3
	gr3 := st3.Tools["grok"]
	gr3.Path = okGrok
	st3.Tools["grok"] = gr3
	for id := range st3.Tools {
		if id != "claude" && id != "grok" {
			delete(st3.Tools, id)
		}
	}
	st3.Plans = []Plan{
		{ID: "claude-a", Tool: "claude", Status: StatusActive, Priority: 10},
		{ID: "grok-x", Tool: "grok", Status: StatusActive, Priority: 9},
	}
	res3, err := RunRole(context.Background(), home3, &st3, "reviewer", "hello", 10*time.Second)
	if err != nil || res3.Tool != "grok" {
		t.Fatalf("auth failure should fall back to grok, got %+v err=%v", res3, err)
	}
	ct := st3.Tools["claude"]
	if ct.Auth.Configured || ct.Runnable || ct.Health != "needs_login" {
		t.Fatalf("auth failure should mark claude needs_login: %+v", ct)
	}
	for _, p := range st3.Plans {
		if p.ID == "claude-a" && (p.Failures != 1 || p.BackoffUntil == nil) {
			t.Fatalf("auth failure should persist failure usage/backoff: %+v", p)
		}
	}
}

func TestPlanDispatchNoSilentFallbackAndPreservesSubscriptions(t *testing.T) {
	now := time.Now()
	st := baseState(now)
	// No active runnable worker: waiting/exhausted/paused/non-runnable must not
	// produce a silent pi-fallback entry.
	for i := range st.Plans {
		st.Plans[i].Status = StatusWaiting
	}
	for id, ts := range st.Tools {
		ts.Runnable = false
		ts.Health = "needs_login"
		st.Tools[id] = ts
	}
	workers, _ := PlanDispatch(st)
	if len(workers) != 0 {
		t.Fatalf("expected zero workers without active runnable plans, got %+v", workers)
	}
	yaml := RenderDispatchYAML(st, "http://127.0.0.1:8099", "/Users/other", workers, nil)
	if strings.Contains(yaml, "pi-fallback") || strings.Contains(yaml, "type: \"pi\"") {
		t.Fatalf("silent pi fallback emitted:\n%s", yaml)
	}

	// Two active claude subscriptions produce two plan-named topology workers.
	st = baseState(now)
	for i := range st.Plans {
		if st.Plans[i].Tool == "claude" {
			st.Plans[i].Status = StatusWaiting
		}
	}
	st.Plans = append(st.Plans,
		Plan{ID: "claude-a", Tool: "claude", Status: StatusActive, Priority: 10},
		Plan{ID: "claude-b", Tool: "claude", Status: StatusActive, Priority: 5},
	)
	workers, _ = PlanDispatch(st)
	names := map[string]bool{}
	for _, w := range workers {
		names[w.Name] = true
	}
	if !names["claude-a"] || !names["claude-b"] || !names["deepseek-pi"] {
		t.Fatalf("expected per-plan workers for multi-subscriptions, got %+v", workers)
	}
}

func TestCairnSyncTracksProgressBackOntoBlackboard(t *testing.T) {
	now := time.Now()
	const title = "Capability topology — all current WIPs (mac1+mac2)"
	posted := []string{}
	probe := DefaultBlackboard(now)
	id1 := probe.WIPs[0].Subtasks[0].ID
	id2 := probe.WIPs[0].Subtasks[1].ID
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && r.URL.Path == "/projects":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "p1", "title": title, "status": "active"}})
		case r.Method == "GET" && r.URL.Path == "/projects/p1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"project": map[string]any{"status": "active"},
				"facts":   []map[string]any{},
				"intents": []map[string]any{
					{"id": "i1", "description": "subtask=" + id1 + " role=reviewer desired=claude@jaretts-macbook-pro plan=claude-code", "worker": "deepseek-pi", "to": "f001", "concluded_at": now.Format(time.RFC3339)},
					{"id": "i2", "description": "subtask=" + id2 + " role=adversarial desired=claude@jaretts-macbook-pro plan=claude-code", "worker": "deepseek-pi"},
				},
				"hints": []map[string]any{},
			})
		case r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/projects/p1/hints"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if s, ok := body["content"].(string); ok {
				posted = append(posted, s)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "h1"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	st := baseState(now)
	bb := DefaultBlackboard(now)
	hh := t.TempDir()
	if _, err := CairnSync(hh, srv.URL, st, &bb); err != nil {
		t.Fatalf("CairnSync: %v", err)
	}
	s0 := bb.WIPs[0].Subtasks[0]
	if s0.Status != "done" || s0.FactID != "f001" || s0.IntentID != "i1" {
		t.Fatalf("completed subtask not synced: %+v", s0)
	}
	s1 := bb.WIPs[0].Subtasks[1]
	if s1.Status != "in_progress" || s1.IntentID != "i2" {
		t.Fatalf("claimed subtask not tracked: %+v", s1)
	}
	foundSnap := false
	for _, h := range posted {
		if strings.Contains(h, id1+"=done") && strings.Contains(h, id2+"=in_progress") {
			foundSnap = true
		}
	}
	if !foundSnap {
		t.Fatalf("progress snapshot hint missing: %v", posted)
	}
}

func TestLoadStateConsumesResetPersistsAndReenforcesLimit(t *testing.T) {
	home := t.TempDir()
	now := time.Now()
	past := now.Add(-time.Hour)
	stale := State{Version: StateVersion, Host: "mac1", Updated: past, Plans: []Plan{{
		ID: "p1", Tool: "grok", Status: StatusExhausted, Used: 1, Limit: 1, Unit: "requests",
		Overage: true, ResetAt: &past, Failures: 2, LastError: "auth", BackoffUntil: &past,
	}}}
	raw, err := json.MarshalIndent(stale, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(StatePath(home)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(StatePath(home), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(home)
	if err != nil {
		t.Fatal(err)
	}
	p := loaded.Plans[0]
	if p.Used != 0 || p.Overage || p.ResetAt != nil || p.Status != StatusActive || p.Failures != 0 || p.BackoffUntil != nil {
		t.Fatalf("LoadState did not consume elapsed reset: %+v", p)
	}
	onDisk, err := os.ReadFile(StatePath(home))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(onDisk), "reset_at") || strings.Contains(string(onDisk), "\"used\"") || strings.Contains(string(onDisk), "\"overage\"") {
		t.Fatalf("consumed reset was not persisted:\n%s", string(onDisk))
	}
	AppendUsage(home, &loaded, UsageEvent{PlanID: "p1", OK: true, Time: now})
	if loaded.Plans[0].Used != 1 || loaded.Plans[0].Status != StatusExhausted {
		t.Fatalf("usage limit must re-enforce after reset: %+v", loaded.Plans[0])
	}
	if err := SaveState(home, loaded); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadState(home)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Plans[0].Used != 1 || reloaded.Plans[0].Status != StatusExhausted {
		t.Fatalf("exhausted usage not persisted after reset: %+v", reloaded.Plans[0])
	}
}

func TestGrokAndLocalModelEnterDispatchTopology(t *testing.T) {
	now := time.Now()
	st := baseState(now)
	localSpec, ok := specByID("ollama")
	if !ok {
		t.Fatalf("missing local-model spec")
	}
	st.Tools["ollama"] = ToolState{ID: "ollama", Label: localSpec.Label, Kind: "cli", Present: true, Runnable: true,
		Auth:   AuthInfo{Configured: true, AuthMode: "local", Plan: "local-model", Detail: map[string]string{"model": "llama3.2"}},
		Health: "ready", Roles: localSpec.Roles, CostTier: localSpec.CostTier, Path: "/bin/true"}
	st.Plans = append(st.Plans, Plan{ID: "ollama-local", Tool: "ollama", Status: StatusActive, Priority: 5, CostTier: "free"})
	workers, _ := PlanDispatch(st)
	kinds := map[string]bool{}
	names := map[string]bool{}
	for _, w := range workers {
		kinds[w.Kind] = true
		names[w.Name] = true
	}
	if !kinds["grok"] || !kinds["local"] {
		t.Fatalf("expected grok and local workers in topology, got %+v", workers)
	}
	if !names["grok-xai"] || !names["ollama-local"] {
		t.Fatalf("expected plan-named grok/local workers, got %+v", workers)
	}
	yaml := RenderDispatchYAML(st, "http://127.0.0.1:8099", "/Users/other", workers, nil)
	if !strings.Contains(yaml, "type: \"grok\"") || !strings.Contains(yaml, "type: \"local\"") {
		t.Fatalf("dispatch yaml missing grok/local worker types:\n%s", yaml)
	}
	dec := Decide(st, "bulk")
	if dec.Chosen == nil {
		t.Fatalf("expected runnable local/grok topology")
	}
}

func TestDetectOllamaLocalModelServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/tags" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"models":[{"name":"llama3.2:latest"},{"name":"qwen3:8b"}]}`))
	}))
	defer srv.Close()
	home := t.TempDir()
	fake := filepath.Join(home, "ollama")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho ollama 0.0.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	getenv := func(key string) string {
		if key == "OLLAMA_BASE_URL" {
			return srv.URL
		}
		return ""
	}
	tools := Detect(home, getenv, func(name string) (string, error) {
		if name == "ollama" {
			return fake, nil
		}
		return "", os.ErrNotExist
	})
	ts := tools["ollama"]
	if !ts.Present || !ts.Auth.Configured || !ts.Runnable || ts.Health != "ready" || ts.Auth.Detail["model"] == "" {
		t.Fatalf("local ollama model not detected runnable: %+v", ts)
	}
}

func TestParsePeerScanOutputRejectsErrorsAndNoise(t *testing.T) {
	if _, err := parsePeerScanOutput(`{"error":"divebar not installed on peer"}`); err == nil || !strings.Contains(err.Error(), "divebar not installed") {
		t.Fatalf("error envelope must be rejected, got %v", err)
	}
	if _, err := parsePeerScanOutput("warning: motd\ntrue\n"); err == nil {
		t.Fatalf("missing JSON must be rejected")
	}
	if _, err := parsePeerScanOutput(`{"host":"mac2","tools":{},"plans":[]}`); err == nil {
		t.Fatalf("empty capability state must be rejected")
	}
	state, err := parsePeerScanOutput("login noise\n" + `{"host":"mac2","tools":{"pi":{"id":"pi","present":true,"runnable":true,"health":"ready"}},"plans":[{"id":"deepseek-pi","tool":"pi","status":"active"}]}` + "\nbye")
	if err != nil {
		t.Fatalf("valid peer snapshot rejected: %v", err)
	}
	if state.Host != "mac2" || len(state.Tools) != 1 || len(state.Plans) != 1 {
		t.Fatalf("unexpected parsed state: %+v", state)
	}
}

func TestEnsureUATWorkflowIsIdempotentOnLaunch(t *testing.T) {
	var hints, intents int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "GET" && r.URL.Path == "/projects/proj_new":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hints":   []any{},
				"intents": []any{},
			})
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/hints"):
			hints++
			w.WriteHeader(201)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/intents"):
			intents++
			w.WriteHeader(201)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	if err := EnsureUATWorkflow(srv.URL, "proj_new", "New flow"); err != nil {
		t.Fatal(err)
	}
	if hints != 1 || intents != 2 {
		t.Fatalf("expected 1 hint + uat + adversarial-uat intents, got hints=%d intents=%d", hints, intents)
	}
	// Second call sees the stored workflow and adds nothing.
	storedHints := 0
	storedIntents := 0
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hints": []any{map[string]any{"content": uatPolicyHint}},
				"intents": []any{
					map[string]any{"description": "uat:proj_new: UAT"},
					map[string]any{"description": "adversarial-uat:proj_new: Adversarial UAT"},
				},
			})
		case "POST":
			if strings.HasSuffix(r.URL.Path, "/hints") {
				storedHints++
			}
			if strings.HasSuffix(r.URL.Path, "/intents") {
				storedIntents++
			}
			w.WriteHeader(201)
		}
	}))
	defer srv2.Close()
	if err := EnsureUATWorkflow(srv2.URL, "proj_new", "New flow"); err != nil {
		t.Fatal(err)
	}
	if storedHints != 0 || storedIntents != 0 {
		t.Fatalf("idempotent call duplicated workflow: hints=%d intents=%d", storedHints, storedIntents)
	}
}
