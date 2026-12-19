package capabilities

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// deepseekDirectReachable reports whether pi can reach the DeepSeek API
// directly from this host. When it cannot (e.g. broken external DNS), pi
// uses the local divebar gateway config as its provider.
func deepseekDirectReachable() bool {
	conn, err := net.DialTimeout("tcp", "api.deepseek.com:443", 2*time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// outputLooksLikeAuthFailure catches CLIs that print a login prompt while
// exiting 0 (Claude Code does this: "Not logged in · Please run /login").
func outputLooksLikeAuthFailure(out string) bool {
	low := strings.ToLower(out)
	for _, bad := range []string{
		"not logged in", "please run /login", "please login", "please log in",
		"login required", "not authenticated", "invalid api key",
		"authentication_error", "authentication failed", "auth failed",
		"unauthorized", "invalid_grant", "token expired", "expired token",
		"session expired", "login expired", "re-authenticate",
		"codex login", "grok --oauth",
	} {
		if strings.Contains(low, bad) {
			return true
		}
	}
	return false
}

// markCredentialAuthFailure marks a tool and its associated plans non-runnable
// after a runtime credential failure so routing immediately fails over and does
// not repeatedly select the expired/unauthenticated capability.
func markCredentialAuthFailure(st *State, tool, planID, output string) {
	if st == nil {
		return
	}
	_ = planID
	if tstate, ok := st.Tools[tool]; ok {
		tstate.Auth.Configured = false
		tstate.Runnable = false
		tstate.Health = "needs_login"
		if tstate.Auth.Detail == nil {
			tstate.Auth.Detail = map[string]string{}
		}
		tstate.Auth.Detail["cli_login"] = "not_logged_in"
		if msg := truncate(output, 160); msg != "" {
			tstate.Auth.Detail["auth_error"] = msg
		}
		tstate.Notes = "runtime authentication failure; re-login required"
		st.Tools[tool] = tstate
	}
}

// outputLooksLikeQuotaExhausted catches CLI quota/usage-limit responses so the
// plan ledger can mark the subscription exhausted instead of retrying it.
func outputLooksLikeQuotaExhausted(out string) bool {
	low := strings.ToLower(out)
	for _, bad := range []string{"usage limit", "rate limit", "quota exceeded", "limit reached", "limit exceeded", "out of credits", "out of usage", "too many requests", "exceeded your"} {
		if strings.Contains(low, bad) {
			return true
		}
	}
	return false
}

// RunResult is the outcome of a routed CLI execution.
type RunResult struct {
	Tool      string `json:"tool"`
	PlanID    string `json:"plan_id,omitempty"`
	Role      string `json:"role"`
	Output    string `json:"output"`
	LatencyMs int64  `json:"latency_ms"`
	Attempts  int    `json:"attempts"`
}

// CommandForCandidate builds the argv for a tool.
func CommandForCandidate(st ToolState, spec ToolSpec, prompt string) ([]string, error) {
	if len(spec.RunArgs) == 0 {
		return nil, fmt.Errorf("%s has no non-interactive runner configured", spec.ID)
	}
	path := st.Path
	if path == "" {
		p, err := exec.LookPath(spec.Binary)
		if err != nil {
			return nil, fmt.Errorf("%s binary not found", spec.ID)
		}
		path = p
	}
	args := spec.RunArgs
	if spec.ID == "pi" && deepseekKey(st, "") != "" && deepseekDirectReachable() {
		args = append([]string{"--provider", "deepseek", "--model", "deepseek-flash", "--no-session", "--no-tools"}, args...)
	}
	model := firstNonEmpty(os.Getenv("OLLAMA_MODEL"), os.Getenv("LOCAL_MODEL"))
	if model == "" && st.Auth.Detail != nil {
		model = st.Auth.Detail["model"]
	}
	if model == "" {
		model = "llama3.2"
	}
	argv := []string{path}
	for _, a := range args {
		a = strings.ReplaceAll(a, "{model}", model)
		a = strings.ReplaceAll(a, "{prompt}", prompt)
		argv = append(argv, a)
	}
	return argv, nil
}

// deepseekKey resolves the DeepSeek API key for pi from the environment or
// the local key file without logging it.
func deepseekKey(st ToolState, home string) string {
	if k := strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY")); k != "" {
		return k
	}
	if home == "" {
		if u, err := os.UserHomeDir(); err == nil {
			home = u
		}
	}
	if home != "" {
		if data, err := os.ReadFile(home + "/.deepseek.key"); err == nil {
			return strings.TrimSpace(string(data))
		}
	}
	return ""
}

// RunRole routes a prompt to the best runnable active agent for a role,
// falling back through the ranked candidates (including multiple subscriptions
// of the same tool) on failure. Usage and failures are persisted.
func RunRole(ctx context.Context, home string, st *State, role, prompt string, timeout time.Duration) (RunResult, error) {
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	dec := Decide(*st, role)
	if dec.Chosen == nil {
		return RunResult{}, fmt.Errorf("no runnable agent for role %q (check login/plans with: divebar capabilities)", role)
	}
	// Build ordered runnable list: chosen first, then other runnable active, then overage.
	var order []Candidate
	seen := map[string]bool{}
	add := func(c Candidate) {
		key := c.Tool + "|" + c.PlanID
		if seen[key] || !c.Runnable {
			return
		}
		seen[key] = true
		order = append(order, c)
	}
	add(*dec.Chosen)
	for _, c := range dec.Ranked {
		if c.Runnable && c.PlanState == StatusActive {
			add(c)
		}
	}
	// Only overage plans may serve as a last-resort fallback; never route to
	// waiting, exhausted or paused plans.
	for _, c := range dec.Ranked {
		if c.Runnable && c.PlanState == StatusOverage {
			add(c)
		}
	}
	hash := sha256.Sum256([]byte(prompt))
	promptHash := hex.EncodeToString(hash[:6])
	var lastErr error
	res := RunResult{Role: dec.Role}
	for _, c := range order {
		spec, ok := specByID(c.Tool)
		if !ok {
			continue
		}
		ts, ok := st.Tools[c.Tool]
		if !ok || !ts.Present || !ts.Runnable || !ts.Auth.Configured || !healthRunnable(ts.Health) {
			continue
		}
		argv, err := CommandForCandidate(ts, spec, prompt)
		if err != nil {
			lastErr = err
			continue
		}
		res.Attempts++
		t0 := time.Now()
		cctx, cancel := context.WithTimeout(ctx, timeout)
		cmd := exec.CommandContext(cctx, argv[0], argv[1:]...)
		cmd.Dir = home
		cmd.Env = os.Environ()
		if c.Tool == "pi" {
			if deepseekDirectReachable() {
				if os.Getenv("DEEPSEEK_API_KEY") == "" {
					if k := deepseekKey(ts, home); k != "" {
						cmd.Env = append(cmd.Env, "DEEPSEEK_API_KEY="+k)
					}
				}
			} else {
				// Use the local gateway-backed pi profile (provider "divebar").
				cmd.Env = append(cmd.Env, "PI_CODING_AGENT_DIR="+filepath.Join(home, ".unreal-agent", "cairn", "pi"))
			}
		}
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		cmdErr := cmd.Run()
		cancel()
		lat := time.Since(t0)
		output := strings.TrimSpace(out.String())
		authFail := outputLooksLikeAuthFailure(output)
		quotaFail := outputLooksLikeQuotaExhausted(output) && (cmdErr != nil || len(output) < 500)
		emptyFail := cmdErr == nil && output == ""
		if cmdErr != nil || authFail || quotaFail || emptyFail {
			ev := UsageEvent{Time: time.Now(), Role: dec.Role, Tool: c.Tool, PlanID: c.PlanID, PromptHash: promptHash,
				Chars: len(prompt), LatencyMs: lat.Milliseconds(), OK: false}
			switch {
			case authFail:
				ev.Error = truncate("auth prompt: "+output, 200)
				lastErr = fmt.Errorf("%s: not authenticated (%s)", c.Tool, truncate(output, 120))
				markCredentialAuthFailure(st, c.Tool, c.PlanID, output)
			case quotaFail:
				ev.Error = truncate("quota/usage exhausted: "+output, 240)
				lastErr = fmt.Errorf("%s: quota/usage exhausted (%s)", c.Tool, truncate(output, 160))
				for i := range st.Plans {
					if st.Plans[i].ID == c.PlanID {
						st.Plans[i].Status = StatusExhausted
						st.Plans[i].Overage = false
						st.Plans[i].Updated = time.Now()
					}
				}
			case cmdErr != nil:
				ev.Error = truncate(cmdErr.Error()+" "+output, 240)
				lastErr = fmt.Errorf("%s: %w", c.Tool, cmdErr)
			default:
				ev.Error = "empty output"
				lastErr = fmt.Errorf("%s: empty output", c.Tool)
			}
			AppendUsage(home, st, ev)
			_ = SaveState(home, *st)
			continue
		}
		ev := UsageEvent{Time: time.Now(), Role: dec.Role, Tool: c.Tool, PlanID: c.PlanID, PromptHash: promptHash,
			Chars: len(prompt), LatencyMs: lat.Milliseconds(), OK: true}
		AppendUsage(home, st, ev)
		_ = SaveState(home, *st)
		return RunResult{Tool: c.Tool, PlanID: c.PlanID, Role: dec.Role, Output: output, LatencyMs: lat.Milliseconds(), Attempts: res.Attempts}, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no runnable candidates")
	}
	res.LatencyMs = 0
	return res, lastErr
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(strings.Join(strings.Fields(s), " "))
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// InstallOrUpgrade executes the tool's install/upgrade command.
func InstallOrUpgrade(ctx context.Context, home string, st *State, id string, upgrade bool, timeout time.Duration) (string, string, error) {
	spec, ok := specByID(id)
	if !ok {
		return "", "", fmt.Errorf("unknown tool %q", id)
	}
	cmdstr := spec.InstallCmd
	if upgrade {
		cmdstr = spec.UpgradeCmd
	}
	if strings.TrimSpace(cmdstr) == "" {
		return "", "", fmt.Errorf("%s has no %s command configured", id, map[bool]string{true: "upgrade", false: "install"}[upgrade])
	}
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, "sh", "-lc", cmdstr)
	cmd.Dir = home
	cmd.Env = append(os.Environ(), "HOME="+home)
	out, err := cmd.CombinedOutput()
	if err == nil {
		// refresh the tool state after install/upgrade
		fresh := Detect(home, os.Getenv, exec.LookPath)
		if st.Tools == nil {
			st.Tools = map[string]ToolState{}
		}
		if ts, ok := fresh[id]; ok {
			st.Tools[id] = ts
		}
		SyncDetectedPlans(st, time.Now())
		_ = SaveState(home, *st)
	}
	return cmdstr, string(out), err
}

// UpsertPlan adds or replaces a plan ledger entry. Unlike the previous
// field-preserving merge, this writes the complete Plan value so callers can
// explicitly clear Used/Limit/Priority/ResetAt/Overage/Account/etc. Use
// UpsertPlanFields (or the CLI) for partial updates where omitted fields must
// keep their previous values.
func UpsertPlan(st *State, p Plan) {
	now := time.Now()
	p.Updated = now
	if p.ID == "" {
		p.ID = p.Tool + "-" + slug(firstNonEmpty(p.PlanName, p.Label, p.Account, "plan"))
	}
	if p.Status == "" {
		p.Status = StatusActive
	}
	if p.Overage || p.Status == StatusOverage {
		p.Overage = true
	}
	for i := range st.Plans {
		if st.Plans[i].ID == p.ID {
			st.Plans[i] = p
			return
		}
	}
	st.Plans = append(st.Plans, p)
}

// PlanPatch contains optional field updates for a plan. Pointer fields let
// callers distinguish "not supplied" from an explicit zero/empty value.
type PlanPatch struct {
	Tool     *string
	Label    *string
	PlanName *string
	Account  *string
	Status   *string
	OAuth    *bool
	Priority *int
	Used     *float64
	Limit    *float64
	Unit     *string
	ResetAt  **time.Time
	Overage  *bool
	CostTier *string
	Notes    *string
	Source   *string
	Updated  time.Time
	AutoSync *bool
}

// UpsertPlanFields applies only the fields present in patch to an existing
// plan (or creates a new one with defaults), allowing explicit clearing.
func UpsertPlanFields(st *State, id string, patch PlanPatch) *Plan {
	idx := -1
	for i := range st.Plans {
		if st.Plans[i].ID == id {
			idx = i
			break
		}
	}
	var p Plan
	if idx >= 0 {
		p = st.Plans[idx]
	} else {
		p = Plan{ID: id, Status: StatusActive}
	}
	if p.ID == "" {
		p.ID = id
	}
	if patch.Tool != nil {
		p.Tool = *patch.Tool
	}
	if patch.Label != nil {
		p.Label = *patch.Label
	}
	if patch.PlanName != nil {
		p.PlanName = *patch.PlanName
	}
	if patch.Account != nil {
		p.Account = *patch.Account
	}
	if patch.Status != nil {
		p.Status = strings.ToLower(strings.TrimSpace(*patch.Status))
	}
	if patch.OAuth != nil {
		p.OAuth = *patch.OAuth
	}
	if patch.Priority != nil {
		p.Priority = *patch.Priority
	}
	if patch.Used != nil {
		p.Used = *patch.Used
	}
	if patch.Limit != nil {
		p.Limit = *patch.Limit
	}
	if patch.Unit != nil {
		p.Unit = *patch.Unit
	}
	if patch.ResetAt != nil {
		p.ResetAt = *patch.ResetAt
	}
	if patch.Overage != nil {
		p.Overage = *patch.Overage
	}
	if patch.CostTier != nil {
		p.CostTier = *patch.CostTier
	}
	if patch.Notes != nil {
		p.Notes = *patch.Notes
	}
	if patch.Source != nil {
		p.Source = *patch.Source
	}
	if patch.AutoSync != nil {
		p.AutoSynced = *patch.AutoSync
	}
	now := time.Now()
	if !patch.Updated.IsZero() {
		now = patch.Updated
	}
	p.Updated = now
	if p.Status == "" {
		p.Status = StatusActive
	}
	if p.Status == StatusOverage || (patch.Overage != nil && *patch.Overage) {
		p.Overage = true
	}
	if idx >= 0 {
		st.Plans[idx] = p
	} else {
		st.Plans = append(st.Plans, p)
	}
	out := p
	return &out
}

// RemovePlan deletes a plan by ID.
func RemovePlan(st *State, id string) bool {
	for i := range st.Plans {
		if st.Plans[i].ID == id {
			st.Plans = append(st.Plans[:i], st.Plans[i+1:]...)
			return true
		}
	}
	return false
}

// FormatPlans renders the multi-subscription ledger.
func FormatPlans(st State) string {
	var b strings.Builder
	plans := append([]Plan(nil), st.Plans...)
	sort.SliceStable(plans, func(i, j int) bool {
		if plans[i].Priority != plans[j].Priority {
			return plans[i].Priority > plans[j].Priority
		}
		return plans[i].ID < plans[j].ID
	})
	for _, p := range plans {
		now := time.Now()
		status, used := planEffective(p, now)
		line := fmt.Sprintf("%-22s tool=%-12s plan=%-22s status=%-9s oauth=%v", p.ID, p.Tool, firstNonEmpty(p.PlanName, "-"), status, p.OAuth)
		if p.Limit > 0 {
			line += fmt.Sprintf(" used=%.0f/%.0f %s", used, p.Limit, p.Unit)
		}
		if planEffectiveOverage(p, status, now) {
			line += " overage=true"
		}
		if p.ResetAt != nil {
			line += " reset=" + p.ResetAt.Format(time.RFC3339)
		}
		if p.Failures > 0 {
			line += fmt.Sprintf(" failures=%d", p.Failures)
		}
		if planBackedOff(p, now) {
			line += " backoff_until=" + p.BackoffUntil.Format(time.RFC3339)
		}
		if p.Account != "" {
			line += " account=" + maskEmail(p.Account)
		}
		if p.Notes != "" {
			line += "  # " + p.Notes
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}

func maskEmail(s string) string {
	if !strings.Contains(s, "@") {
		return s
	}
	parts := strings.SplitN(s, "@", 2)
	if len(parts[0]) <= 1 {
		return "*@" + parts[1]
	}
	return parts[0][:1] + "***@" + parts[1]
}

// FormatTools renders the indexed tools and their health/auth.
func FormatTools(st State) string {
	var b strings.Builder
	for _, id := range sortedToolIDs(st.Tools) {
		ts := st.Tools[id]
		status := ts.Health
		if status == "" {
			if !ts.Present {
				status = "missing"
			} else {
				status = "present"
			}
		}
		line := fmt.Sprintf("%-16s %-11s %-12s", id, status, ts.Kind)
		if ts.Version != "" {
			line += " v=" + truncate(ts.Version, 42)
		}
		if ts.Kind == "cli" || ts.Kind == "api" {
			line += " runnable=" + fmt.Sprint(ts.Runnable)
		}
		if ts.Auth.Configured {
			auth := "auth=" + firstNonEmpty(ts.Auth.AuthMode, "yes")
			if ts.Auth.Plan != "" {
				auth += " plan=" + truncate(ts.Auth.Plan, 30)
			}
			if ts.Auth.Email != "" {
				auth += " acct=" + maskEmail(ts.Auth.Email)
			}
			line += " " + auth
		}
		if p := BestPlan(st, id); p != nil {
			line += fmt.Sprintf(" ledger=%s(%s)", p.ID, EffectiveStatus(*p))
		}
		if ts.Path != "" {
			line += " path=" + ts.Path
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}

// FormatRoute renders a routing decision and the full ranked list.
func FormatRoute(dec RouteDecision, all bool) string {
	var b strings.Builder
	chosen := "(none runnable)"
	if dec.Chosen != nil {
		chosen = fmt.Sprintf("%s [%s] plan=%s state=%s score=%.1f", dec.Chosen.Tool, dec.Chosen.Label, firstNonEmpty(dec.Chosen.PlanID, "-"), firstNonEmpty(dec.Chosen.PlanState, "-"), dec.Chosen.Score)
	}
	fmt.Fprintf(&b, "role=%s chosen=%s\n", dec.Role, chosen)
	b.WriteString("ranked:\n")
	for i, c := range dec.Ranked {
		if !all && i >= 8 {
			break
		}
		fmt.Fprintf(&b, "  %2d. %-14s score=%6.1f role=%.2f runnable=%-5v health=%-11s plan=%-20s state=%-9s cost=%s\n",
			i+1, c.Tool, c.Score, c.RoleScore, c.Runnable, c.Health, firstNonEmpty(c.PlanID, "-"), firstNonEmpty(c.PlanState, "-"), firstNonEmpty(c.CostTier, "-"))
	}
	return b.String()
}
