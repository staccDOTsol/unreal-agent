package capabilities

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const StateVersion = 1

// PeerMaxAge is the maximum age of a peer capability snapshot that may be
// used for assignment or remote dispatch. Older scans are stale and expire so
// an unreachable peer can never keep attracting work.
const PeerMaxAge = 30 * time.Minute

// PeerFresh reports whether a peer snapshot is usable for routing/dispatch.
func PeerFresh(peer PeerState, now time.Time) bool {
	if peer.Error != "" || len(peer.Tools) == 0 {
		return false
	}
	if peer.ScannedAt.IsZero() {
		return false
	}
	return now.Sub(peer.ScannedAt) <= PeerMaxAge
}

// NormalizePeers expires stale peer snapshots by clearing their tools/plans
// and recording an explicit stale error. Returns true when anything changed.
func NormalizePeers(st *State, now time.Time) bool {
	if st == nil || len(st.Peers) == 0 {
		return false
	}
	changed := false
	for host, peer := range st.Peers {
		if peer.Error != "" {
			continue
		}
		if peer.ScannedAt.IsZero() || now.Sub(peer.ScannedAt) > PeerMaxAge {
			scanned := "never"
			if !peer.ScannedAt.IsZero() {
				scanned = peer.ScannedAt.Format(time.RFC3339)
			}
			peer.Error = fmt.Sprintf("stale peer scan (%s older than %s)", scanned, PeerMaxAge)
			peer.Tools = nil
			peer.Plans = nil
			st.Peers[host] = peer
			changed = true
		}
	}
	return changed
}

// DirectiveSummary is the tracked directive ("divebar track this entire msg").
const DirectiveSummary = "Index and actively manage agentic CLIs/apps/APIs across local + SSH peers; track multi-subscription plans, OAuth account/plan binding, usage, quotas and reset windows; install/upgrade CLIs where and when needed; dynamically route roles (reviewer, adversarial tester, coder, planner, researcher, summarizer, bulk cheap worker) to the best available capability by quality, plan status and remaining usage; prefer better active plans (e.g. Claude/Codex/Grok) over weaker fallbacks, keep DeepSeek-in-pi as cheap frontier workhorse when appropriate; browser default is always Brave with the default profile."

const DirectiveFull = `# Tracked directive (divebar capabilities)

Date: 2026-12-18

User directive:
> this thing really shud index ne good agentic cli anc ACTIVELY MANAAGE CAPABILIES v usage; among all; ok for multisub types... install/upgrade clis where/when need log w oauth shit to the PLAN.
> LFG.
> cuz we ain't needa deepseek lane/workershit if claudeor whoever better; if claude or astra 6.3 or WHOEVER bettr reviewer/adversarial test00r/whatever, by topologies that are dynamic n fluid. YOU LOVE DEEPSEEK in pi cuz both frontierish n deadcheap.
> GO impl allll (divebar track this entire msg)

Operational notes from the same message:
- Claude Desktop is on this computer and on the other Mac via SSH.
- Claude Code usage reset landed TODAY (2026-12-18).
- Antigravity and the $500/mo ChatGPT plan are still waiting.
- Grok has been working continuously with no overage.
- Cursor has overage (deprioritize unless no better option).
- DeepSeek in pi is the cheap frontier workhorse.
- Browser preference: always Brave, default profile.
`

func StatePath(home string) string {
	return filepath.Join(home, ".unreal-agent", "capabilities.json")
}
func UsagePath(home string) string {
	return filepath.Join(home, ".unreal-agent", "capabilities_usage.jsonl")
}
func DirectivePath(home string) string {
	return filepath.Join(home, ".unreal-agent", "capability_directive.md")
}

func DefaultPlans(now time.Time) []Plan {
	return []Plan{
		{ID: "claude-code", Tool: "claude", Label: "Claude Code", PlanName: "Ultra", Status: StatusActive, OAuth: true, Priority: 10,
			Notes: "Usage reset landed TODAY (2026-12-18). Preferred reviewer/adversarial/coder.", Source: "plan ledger", Updated: now},
		{ID: "chatgpt-500", Tool: "codex", Label: "ChatGPT / Codex", PlanName: "ChatGPT Pro Max", Status: StatusWaiting, OAuth: true, Priority: 8,
			Notes: "$500/mo ChatGPT still waiting; deprioritized until active.", Source: "plan ledger", Updated: now},
		{ID: "chatgpt-desktop-500", Tool: "chatgpt-desktop", Label: "ChatGPT Desktop ($500/mo)", PlanName: "ChatGPT Pro Max", Status: StatusWaiting, OAuth: true, Priority: 8,
			Notes: "ChatGPT $500/mo still waiting.", Source: "plan ledger", Updated: now},
		{ID: "antigravity", Tool: "antigravity", Label: "Antigravity", PlanName: "Antigravity", Status: StatusWaiting, OAuth: true, Priority: 7,
			Notes: "Still waiting; not routed until active.", Source: "plan ledger", Updated: now},
		{ID: "grok-xai", Tool: "grok", Label: "Grok", PlanName: "xAI Grok", Status: StatusActive, OAuth: true, Priority: 9,
			Notes: "Working continuously; no overage.", Source: "plan ledger", Updated: now},
		{ID: "cursor-agent", Tool: "cursor-agent", Label: "Cursor Agent", PlanName: "Cursor", Status: StatusOverage, OAuth: true, Overage: true, Priority: 3,
			Notes: "Overage — deprioritize unless no better option.", Source: "plan ledger", Updated: now},
		{ID: "deepseek-pi", Tool: "pi", Label: "Pi + DeepSeek", PlanName: "DeepSeek", Status: StatusActive, OAuth: false, Priority: 6, CostTier: "cheap",
			Notes: "Frontierish + dead cheap; bulk/cheap worker preference (sign in with: pi auth login deepseek).", Source: "plan ledger", Updated: now},
	}
}

// LoadState reads the state file and applies defaults if missing.
func LoadState(home string) (State, error) {
	now := time.Now()
	st := State{Version: StateVersion, Host: hostname(), Directive: DirectiveSummary, Tools: map[string]ToolState{}, Peers: map[string]PeerState{}}
	path := StatePath(home)
	if data, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(data, &st) == nil {
			if st.Tools == nil {
				st.Tools = map[string]ToolState{}
			}
			if st.Peers == nil {
				st.Peers = map[string]PeerState{}
			}
			if st.Version == 0 {
				st.Version = StateVersion
			}
			if len(st.Plans) == 0 {
				st.Plans = DefaultPlans(now)
			}
			if st.Directive == "" {
				st.Directive = DirectiveSummary
			}
			if st.Host == "" {
				st.Host = hostname()
			}
			// Consume elapsed reset windows on every load path so stored Used /
			// Overage are actually cleared and persisted instead of being
			// masked forever by effective-status display helpers.
			changed := NormalizeResets(&st, now)
			if NormalizePeers(&st, now) {
				changed = true
			}
			if changed {
				st.Updated = now
				_ = SaveState(home, st)
			}
			_ = ensureDirectiveFile(home)
			return st, nil
		}
	}
	st.Plans = DefaultPlans(now)
	st.Updated = now
	_ = ensureDirectiveFile(home)
	return st, nil
}

func hostname() string {
	h, _ := os.Hostname()
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), ".local"))
}

func ensureDirectiveFile(home string) error {
	path := DirectivePath(home)
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	return os.WriteFile(path, []byte(DirectiveFull), 0o644)
}

// SaveState writes state atomically with 0600 (it can contain account emails).
func SaveState(home string, st State) error {
	now := time.Now()
	// Never persist an elapsed ResetAt alongside stale usage/overage: consume
	// the reset first so reloads cannot resurrect a permanently free plan.
	NormalizeResets(&st, now)
	st.Updated = now
	if st.Version == 0 {
		st.Version = StateVersion
	}
	if st.Tools == nil {
		st.Tools = map[string]ToolState{}
	}
	if st.Peers == nil {
		st.Peers = map[string]PeerState{}
	}
	if st.Directive == "" {
		st.Directive = DirectiveSummary
	}
	path := StatePath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func slug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if ok {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

// SyncDetectedPlans binds OAuth account/plan metadata from scanned tools into
// the plan ledger without overwriting user-declared status/notes/limits.
func SyncDetectedPlans(st *State, now time.Time) {
	for _, tool := range sortedToolIDs(st.Tools) {
		ts := st.Tools[tool]
		if !ts.Present || ts.Kind != "cli" {
			continue
		}
		if !ts.Auth.Configured {
			// Expired OAuth/JWT credentials invalidate every plan bound to the
			// tool: mark them non-runnable (backoff-demoted) until re-auth.
			if ts.Auth.Detail != nil && ts.Auth.Detail["expired"] == "true" {
				msg := "authentication required: " + firstNonEmpty(ts.Auth.Detail["expired_reason"], "credentials expired")
				for i := range st.Plans {
					p := &st.Plans[i]
					if p.Tool != tool {
						continue
					}
					if !strings.Contains(strings.ToLower(p.LastError), "auth") {
						p.Failures++
					}
					p.LastError = msg
					until := now.Add(30 * time.Minute)
					p.BackoffUntil = &until
					p.Updated = now
				}
			}
			continue
		}
		if tool == "cursor-agent" {
			// The cursor CLI config does not prove an OAuth session; keep only ledger state unless auto plan exists.
		}
		// Match ledger plans for this tool by account. Multiple accounts can
		// match only when their Account equals the detected account; blank
		// placeholder accounts bind to at most one plan (the highest priority).
		var matchIdx []int
		var blankIdx []int
		for i := range st.Plans {
			if st.Plans[i].Tool != tool {
				continue
			}
			acct := st.Plans[i].Account
			if acct == "" {
				blankIdx = append(blankIdx, i)
				continue
			}
			if (ts.Auth.Email != "" && strings.EqualFold(acct, ts.Auth.Email)) || (ts.Auth.Account != "" && strings.EqualFold(acct, ts.Auth.Account)) {
				matchIdx = append(matchIdx, i)
			}
		}
		if len(matchIdx) == 0 && len(blankIdx) > 0 {
			matchIdx = []int{blankIdx[0]}
		}
		if len(matchIdx) == 0 {
			planName := firstNonEmpty(ts.Auth.Plan, tool)
			if tool == "codex" {
				planName = "ChatGPT Pro Max (promax)"
			}
			acct := firstNonEmpty(ts.Auth.Account, ts.Auth.Email)
			pid := tool + "-" + slug(firstNonEmpty(ts.Auth.Plan, acct, "oauth"))
			if pid == tool+"-" {
				pid = tool + "-oauth"
			}
			p := Plan{ID: pid, Tool: tool, Label: ts.Label, PlanName: planName, Account: acct, Status: StatusActive,
				OAuth: ts.Auth.AuthMode == "oauth" || strings.Contains(strings.ToLower(ts.Auth.Source), "oauth") || strings.Contains(strings.ToLower(ts.Auth.Source), "oidc"), Source: ts.Auth.Source, Updated: now, AutoSynced: true}
			if tool == "pi" {
				p.CostTier = "cheap"
			}
			// avoid duplicate IDs
			id := p.ID
			for n := 2; ; n++ {
				dup := false
				for _, q := range st.Plans {
					if q.ID == id {
						dup = true
						break
					}
				}
				if !dup {
					break
				}
				id = fmt.Sprintf("%s-%d", p.ID, n)
			}
			p.ID = id
			st.Plans = append(st.Plans, p)
			continue
		}
		for _, i := range matchIdx {
			existing := &st.Plans[i]
			before := *existing
			if ts.Auth.Email != "" && (existing.Account == "" || strings.EqualFold(existing.Account, ts.Auth.Email)) {
				existing.Account = ts.Auth.Email
			} else if existing.Account == "" && ts.Auth.Account != "" {
				existing.Account = ts.Auth.Account
			}
			if ts.Auth.Plan != "" && (existing.PlanName == "" || existing.AutoSynced) {
				existing.PlanName = ts.Auth.Plan
			}
			if existing.CostTier == "" && ts.Auth.AuthMode == "api_key" {
				existing.CostTier = "api"
			}
			if ts.Auth.AuthMode == "api_key" && existing.CostTier == "api" {
				existing.CostTier = "cheap"
			}
			if existing.Source == "" || existing.AutoSynced || strings.HasPrefix(existing.Source, "~") {
				existing.Source = firstNonEmpty(ts.Auth.Source, existing.Source)
			}
			if ts.Auth.AuthMode == "oauth" || strings.Contains(strings.ToLower(ts.Auth.Source), "oauth") || strings.Contains(strings.ToLower(ts.Auth.Source), "oidc") {
				existing.OAuth = true
			}
			// A healthy, authenticated detection clears any prior runtime
			// credential-failure demotion so re-login restores the plan.
			if ts.Runnable && ts.Auth.Configured && (existing.BackoffUntil != nil || strings.Contains(strings.ToLower(existing.LastError), "auth")) {
				existing.Failures = 0
				existing.LastError = ""
				existing.BackoffUntil = nil
			}
			if *existing != before {
				existing.Updated = now
			}
		}
	}
	sort.SliceStable(st.Plans, func(i, j int) bool {
		if st.Plans[i].Priority != st.Plans[j].Priority {
			return st.Plans[i].Priority > st.Plans[j].Priority
		}
		return st.Plans[i].ID < st.Plans[j].ID
	})
}

func sortedToolIDs(tools map[string]ToolState) []string {
	out := make([]string, 0, len(tools))
	for id := range tools {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// Scan detects tools locally and syncs auth/plan bindings.
func Scan(home string, getenv func(string) string, lookpath func(string) (string, error)) (State, error) {
	st, err := LoadState(home)
	if err != nil {
		return st, err
	}
	now := time.Now()
	st.Tools = Detect(home, getenv, lookpath)
	if st.Host == "" {
		st.Host = hostname()
	}
	// Consume reset windows before auth sync so a reset can clear stale
	// backoff/failures, while still-current credential failures get re-demoted
	// below by SyncDetectedPlans.
	NormalizeResets(&st, now)
	NormalizePeers(&st, now)
	SyncDetectedPlans(&st, now)
	st.Updated = now
	return st, SaveState(home, st)
}

// NormalizeResets consumes any ResetAt windows that have elapsed: usage is
// cleared, the plan returns to active, and overage is cleared. Returns true
// when anything changed.
func NormalizeResets(st *State, now time.Time) bool {
	if st == nil {
		return false
	}
	changed := false
	for i := range st.Plans {
		p := &st.Plans[i]
		if p.ResetAt == nil || p.ResetAt.IsZero() || now.Before(*p.ResetAt) {
			continue
		}
		if p.Used != 0 || p.Overage || p.ResetAt != nil || p.Failures != 0 || p.BackoffUntil != nil || p.Status != StatusActive {
			p.Used = 0
			p.Overage = false
			p.ResetAt = nil
			p.Status = StatusActive
			p.Failures = 0
			p.LastError = ""
			p.BackoffUntil = nil
			p.Updated = now
			changed = true
		}
	}
	return changed
}

// AppendUsage appends a usage event to the JSONL ledger and updates plan usage.
func AppendUsage(home string, st *State, ev UsageEvent) {
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	NormalizeResets(st, ev.Time)
	_ = os.MkdirAll(filepath.Dir(UsagePath(home)), 0o755)
	if f, err := os.OpenFile(UsagePath(home), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		if b, e := json.Marshal(ev); e == nil {
			_, _ = f.Write(append(b, '\n'))
		}
		_ = f.Close()
	}
	if st != nil && ev.PlanID != "" {
		for i := range st.Plans {
			if st.Plans[i].ID != ev.PlanID {
				continue
			}
			p := &st.Plans[i]
			if ev.OK {
				p.Used += 1
				p.Failures = 0
				p.LastError = ""
				p.BackoffUntil = nil
				if p.Limit > 0 && p.Used >= p.Limit {
					p.Status = StatusExhausted
					p.Overage = false
				}
			} else {
				// Persist failed attempts with exponential demotion/backoff so
				// repeated loops skip the failing subscription instead of
				// retrying it on every routing decision.
				p.Failures++
				msg := strings.TrimSpace(ev.Error)
				if len(msg) > 200 {
					msg = msg[:200]
				}
				p.LastError = msg
				shift := p.Failures - 1
				if shift < 0 {
					shift = 0
				}
				if shift > 6 {
					shift = 6
				}
				d := 30 * time.Second * time.Duration(1<<uint(shift))
				if d > time.Hour {
					d = time.Hour
				}
				until := ev.Time.Add(d)
				p.BackoffUntil = &until
			}
			p.Updated = ev.Time
			break
		}
	}
}

// EffectiveStatus returns the reset/limit-effective status for display/routing.
func EffectiveStatus(p Plan) string {
	status, _ := planEffective(p, time.Now())
	return status
}
