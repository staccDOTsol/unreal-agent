package capabilities

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

func planStatusFactor(status string) float64 {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case StatusActive, "":
		return 1.0
	case StatusOverage:
		return 0.42
	case StatusWaiting:
		return 0.12
	case StatusExhausted:
		return 0.04
	case StatusPaused:
		return 0.08
	default:
		return 0.5
	}
}

func statusRank(status string) int {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case StatusActive, "":
		return 5
	case StatusOverage:
		return 4
	case StatusWaiting:
		return 3
	case StatusPaused:
		return 2
	case StatusExhausted:
		return 1
	default:
		return 0
	}
}

func resetDue(p Plan, now time.Time) bool {
	return p.ResetAt != nil && !p.ResetAt.IsZero() && !now.Before(*p.ResetAt)
}

// planEffective returns the plan's effective status and used units after
// applying reset windows and usage limits, without mutating stored state.
func planEffective(p Plan, now time.Time) (string, float64) {
	status := strings.ToLower(strings.TrimSpace(p.Status))
	if status == "" {
		status = StatusActive
	}
	used := p.Used
	// Defensive fallback for raw in-memory states that have not passed through
	// LoadState/SaveState/NormalizeResets yet. Persisted state consumes resets
	// (clearing Used/Overage/ResetAt) instead of relying on this view forever.
	if resetDue(p, now) {
		status = StatusActive
		used = 0
	}
	if status == StatusActive && p.Limit > 0 && used >= p.Limit {
		status = StatusExhausted
	}
	return status, used
}

// planEffectiveOverage reports whether the overage penalty should apply after
// applying an elapsed reset window (a consumed reset clears stale overage).
func planEffectiveOverage(p Plan, status string, now time.Time) bool {
	if status == StatusOverage {
		return true
	}
	if resetDue(p, now) {
		return false
	}
	return p.Overage
}

// planBackedOff reports whether a recent runtime failure is still inside its
// demotion/backoff window.
func planBackedOff(p Plan, now time.Time) bool {
	return p.BackoffUntil != nil && now.Before(*p.BackoffUntil)
}

func planUsableAt(p Plan, now time.Time) bool {
	status, _ := planEffective(p, now)
	if status == StatusWaiting || status == StatusExhausted || status == StatusPaused {
		return false
	}
	return !planBackedOff(p, now)
}

func planUsable(p Plan) bool {
	return planUsableAt(p, time.Now())
}

func remainingFraction(p Plan, status string, used float64) (float64, bool) {
	if status != StatusActive && status != StatusOverage {
		return 0, false
	}
	if p.Limit > 0 {
		rem := 1 - used/p.Limit
		if rem < 0 {
			rem = 0
		}
		if rem > 1 {
			rem = 1
		}
		return rem, true
	}
	return 0, false
}

// BestPlan returns the most useful plan for a tool using reset-effective
// status, remaining usage, priority and recency.
func BestPlan(st State, tool string) *Plan {
	now := time.Now()
	var best, fallback *Plan
	for i := range st.Plans {
		p := st.Plans[i]
		if p.Tool != tool {
			continue
		}
		cp := p
		if fallback == nil || betterPlanAt(cp, *fallback, now) {
			fallback = &cp
		}
		if !planUsableAt(p, now) {
			continue
		}
		if best == nil || betterPlanAt(cp, *best, now) {
			best = &cp
		}
	}
	// If every plan is unusable (waiting/exhausted), still return the best
	// effective-status one for display only.
	if best != nil {
		return best
	}
	return fallback
}

func betterPlan(a, b Plan) bool {
	return betterPlanAt(a, b, time.Now())
}

func betterPlanAt(a, b Plan, now time.Time) bool {
	sa, ua := planEffective(a, now)
	sb, ub := planEffective(b, now)
	ra, rb := statusRank(sa), statusRank(sb)
	if ra != rb {
		return ra > rb
	}
	fa, oka := remainingFraction(a, sa, ua)
	fb, okb := remainingFraction(b, sb, ub)
	if oka && okb && fa != fb {
		return fa > fb
	}
	if !oka && !okb && ua != ub && sa == StatusActive && sb == StatusActive {
		return ua < ub
	}
	if a.Priority != b.Priority {
		return a.Priority > b.Priority
	}
	return a.Updated.After(b.Updated)
}

// PlanForCandidate returns best plan for a tool (may be nil).
func planForTool(st State, tool string) *Plan {
	return BestPlan(st, tool)
}

func roleScore(ts ToolState, role string) float64 {
	if ts.Roles == nil {
		return 0
	}
	role = strings.ToLower(strings.TrimSpace(role))
	if role == "" {
		role = "default"
	}
	if v, ok := ts.Roles[role]; ok {
		return v
	}
	if v, ok := ts.Roles["default"]; ok {
		return v * 0.9
	}
	return 0
}

func healthRunnable(health string) bool {
	switch strings.ToLower(strings.TrimSpace(health)) {
	case "", "ready":
		return true
	default:
		return false
	}
}

func specByID(id string) (ToolSpec, bool) {
	for _, s := range Specs() {
		if s.ID == id {
			return s, true
		}
	}
	// Accept common local-model capability aliases (synthetic states, peer
	// snapshots and older ledgers) by resolving them to the ollama runner.
	if WorkerKind(id) == "local" {
		for _, s := range Specs() {
			if s.ID == "ollama" {
				s.ID = id
				return s, true
			}
		}
	}
	return ToolSpec{}, false
}

// ScoreCandidates ranks candidates for a role. Each subscription/plan of a
// tool is emitted as its own candidate so multi-subscription accounts can be
// compared and failed over independently.
func ScoreCandidates(st State, role string) []Candidate {
	role = strings.ToLower(strings.TrimSpace(role))
	if role == "" {
		role = "default"
	}
	now := time.Now()
	var out []Candidate
	for _, id := range sortedToolIDs(st.Tools) {
		ts := st.Tools[id]
		spec, _ := specByID(id)
		rs := roleScore(ts, role)
		if rs <= 0 && ts.Kind != "cli" {
			continue
		}
		if rs <= 0 {
			rs = 0.3
		}
		toolRunnable := ts.Present && ts.Runnable && len(spec.RunArgs) > 0 && ts.Auth.Configured
		healthOK := healthRunnable(ts.Health)
		if !healthOK {
			toolRunnable = false
		}
		var plans []Plan
		for _, p := range st.Plans {
			if p.Tool == id {
				plans = append(plans, p)
			}
		}
		if len(plans) == 0 {
			cp := Plan{ID: "", Tool: id, Status: StatusWaiting}
			if ts.Auth.Configured {
				cp.Status = StatusActive
			}
			plans = append(plans, cp)
		}
		for _, pl := range plans {
			plan := pl
			var c Candidate
			status, used := planEffective(plan, now)
			planSet := plan.ID != ""
			if !planSet {
				status = StatusWaiting
				if ts.Auth.Configured {
					status = StatusActive
				}
			}
			c = Candidate{Tool: id, Label: ts.Label, Role: role, RoleScore: rs, Health: ts.Health, Auth: ts.Auth.Plan,
				CostTier: firstNonEmpty(ts.CostTier, spec.CostTier)}
			if planSet {
				c.PlanID = plan.ID
				c.PlanName = firstNonEmpty(plan.PlanName, plan.Label)
			}
			c.PlanState = status
			usable := status == StatusActive || status == StatusOverage
			if planSet && planBackedOff(plan, now) {
				usable = false
			}
			c.Runnable = toolRunnable && usable
			factor := planStatusFactor(status)
			overage := planSet && planEffectiveOverage(plan, status, now)
			if overage {
				factor *= 0.85
			}
			if planSet && plan.Limit > 0 {
				remaining := 1 - (used / plan.Limit)
				if remaining < 0 {
					remaining = 0
				}
				if remaining > 1 {
					remaining = 1
				}
				factor *= 0.55 + 0.45*remaining
				c.Reasons = append(c.Reasons, fmt.Sprintf("usage %.0f/%.0f %s", used, plan.Limit, plan.Unit))
			} else if planSet && used > 0 {
				factor *= 1.0 / (1.0 + 0.03*used)
				c.Reasons = append(c.Reasons, fmt.Sprintf("used %.0f", used))
			}
			costFactor := 1.0
			tier := strings.ToLower(c.CostTier)
			switch strings.ToLower(role) {
			case "bulk", "summarizer":
				if tier == "cheap" || (planSet && plan.CostTier == "cheap") {
					costFactor = 1.2
				} else if tier == "subscription" {
					costFactor = 0.85
				}
			default:
				if tier == "cheap" {
					costFactor = 0.82
				} else if tier == "subscription" {
					costFactor = 1.05
				}
			}
			if tier == "overage" || overage {
				costFactor *= 0.5
			}
			score := rs * 100 * factor * costFactor
			if !ts.Present {
				score = 0
				c.Reasons = append(c.Reasons, "not installed")
			} else if len(spec.RunArgs) == 0 {
				score = 0
				c.Reasons = append(c.Reasons, "no non-interactive runner")
			} else if !ts.Auth.Configured {
				score = 0
				c.Reasons = append(c.Reasons, "login required")
			} else if !healthOK {
				score = 0
				c.Reasons = append(c.Reasons, "health "+firstNonEmpty(ts.Health, "unknown"))
			} else if !ts.Runnable {
				score = 0
				c.Reasons = append(c.Reasons, "not runnable: "+firstNonEmpty(ts.Notes, ts.Health))
			}
			if planSet {
				c.Reasons = append(c.Reasons, "plan "+plan.ID+"="+status)
				if !(status == StatusActive || status == StatusOverage) {
					score = 0
					c.Reasons = append(c.Reasons, "plan unusable: "+status)
				}
				if planBackedOff(plan, now) {
					score = 0
					c.Reasons = append(c.Reasons, "backoff demotion")
				}
			}
			if !c.Runnable {
				score = 0
			}
			c.Score = math.Round(score*10) / 10
			out = append(out, c)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Runnable != out[j].Runnable {
			return out[i].Runnable
		}
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if out[i].Tool != out[j].Tool {
			return out[i].Tool < out[j].Tool
		}
		return out[i].PlanID < out[j].PlanID
	})
	return out
}

// Decide chooses the best runnable active candidate for a role.
func Decide(st State, role string) RouteDecision {
	ranked := ScoreCandidates(st, role)
	dec := RouteDecision{Role: strings.ToLower(strings.TrimSpace(role)), Ranked: ranked, Generated: time.Now()}
	if dec.Role == "" {
		dec.Role = "default"
	}
	for i := range ranked {
		c := ranked[i]
		if !c.Runnable || c.PlanState != StatusActive {
			continue
		}
		dec.Chosen = &ranked[i]
		return dec
	}
	for i := range ranked {
		if ranked[i].Runnable && ranked[i].PlanState == StatusOverage {
			dec.Chosen = &ranked[i]
			return dec
		}
	}
	return dec
}

// WorkerKind maps tool IDs to Cairn worker types.
func WorkerKind(tool string) string {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "claude":
		return "claudecode"
	case "codex":
		return "codex"
	case "pi":
		return "pi"
	case "grok":
		return "grok"
	case "ollama", "local", "local-llm", "local-model", "llama", "llama-cli", "llama-server", "vllm", "lmstudio", "qwen":
		return "local"
	default:
		return ""
	}
}

// cairnUncapped is the sentinel for "no arbitrary worker/project cap". Cairn's
// config schema requires positive integers, so this is effectively unlimited;
// real concurrency is bounded by the host and the model endpoints, not by an
// invented number like 8.
const cairnUncapped = 1000000

// DispatchWorker is a generated Cairn local worker.
type DispatchWorker struct {
	Name      string
	Kind      string
	TaskTypes []string
	Priority  int
	Max       int
	Tool      string
	Role      string
	Score     float64
}

// PlanDispatch selects the dynamic worker topology from capability + usage state.
// Workers are ranked across all supported roles (not only adversarial), preserve
// multiple subscriptions/plans of the same tool as distinct plan-named workers,
// and include only active runnable Cairn-capable tools. Waiting/exhausted/paused
// plans are never selected; runnable overage plans are used only as a last
// resort when no active worker exists.
func PlanDispatch(st State) (workers []DispatchWorker, skipped []Candidate) {
	type aggregate struct {
		candidate Candidate
		total     float64
		count     int
		bestScore float64
		bestRole  string
	}
	byKey := map[string]*aggregate{}
	var keys []string
	for _, role := range RoleNames {
		for _, c := range ScoreCandidates(st, role) {
			if c.Tool == "" || WorkerKind(c.Tool) == "" {
				continue
			}
			key := c.Tool + "|" + c.PlanID
			agg := byKey[key]
			if agg == nil {
				cc := c
				agg = &aggregate{candidate: cc, bestScore: c.Score, bestRole: role}
				byKey[key] = agg
				keys = append(keys, key)
			}
			agg.total += c.Score
			agg.count++
			if c.Score > agg.bestScore {
				agg.bestScore = c.Score
				agg.bestRole = role
			}
		}
	}
	ranked := make([]Candidate, 0, len(keys))
	for _, key := range keys {
		agg := byKey[key]
		c := agg.candidate
		if agg.count > 0 {
			c.Score = math.Round((agg.total/float64(agg.count))*10) / 10
		}
		c.Role = agg.bestRole
		ranked = append(ranked, c)
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].Runnable != ranked[j].Runnable {
			return ranked[i].Runnable
		}
		if ranked[i].Score != ranked[j].Score {
			return ranked[i].Score > ranked[j].Score
		}
		if ranked[i].Tool != ranked[j].Tool {
			return ranked[i].Tool < ranked[j].Tool
		}
		return ranked[i].PlanID < ranked[j].PlanID
	})
	seen := map[string]bool{}
	var overage []Candidate
	addWorker := func(c Candidate, kind string) {
		key := c.Tool + "|" + c.PlanID
		if seen[key] {
			return
		}
		seen[key] = true
		name := c.Tool + "-worker"
		if c.PlanID != "" {
			name = c.PlanID
		}
		maxRun := cairnUncapped
		workers = append(workers, DispatchWorker{Name: name, Kind: kind, TaskTypes: []string{"bootstrap", "reason", "explore"},
			Priority: len(workers), Max: maxRun, Tool: c.Tool, Role: firstNonEmpty(c.Role, "default"), Score: c.Score})
	}
	for _, c := range ranked {
		kind := WorkerKind(c.Tool)
		if !c.Runnable || c.PlanState == StatusWaiting || c.PlanState == StatusExhausted || c.PlanState == StatusPaused {
			skipped = append(skipped, c)
			continue
		}
		if c.PlanState == StatusOverage {
			overage = append(overage, c)
			continue
		}
		addWorker(c, kind)
	}
	if len(workers) == 0 && len(overage) > 0 {
		for _, c := range overage {
			addWorker(c, WorkerKind(c.Tool))
		}
	} else {
		skipped = append(skipped, overage...)
	}
	return workers, skipped
}

// RenderDispatchYAML produces a local-mode Cairn dispatch.yaml from the
// dynamic capability topology.
func RenderDispatchYAML(st State, serverURL, home string, workers []DispatchWorker, skipped []Candidate) string {
	if strings.TrimSpace(serverURL) == "" {
		serverURL = "http://127.0.0.1:8099"
	}
	// Never emit a silent local/pi fallback for missing or unusable workers:
	// callers must refuse to write a topology with zero active runnable workers.
	// No arbitrary worker/project caps. The user never asked for a fixed
	// worker count; scheduler concurrency is bounded by host/endpoint capacity.
	maxWorkers := cairnUncapped
	var b strings.Builder
	b.WriteString("# managed-by: divebar-capabilities (dynamic topology from plan/usage state; do not overwrite)\n")
	fmt.Fprintf(&b, "server: %q\n\n", serverURL)
	b.WriteString("runtime:\n  execution: local\n  worker_healthcheck: disabled\n")
	fmt.Fprintf(&b, "  max_workers: %d\n  max_running_projects: %d\n  max_project_workers: %d\n", maxWorkers, cairnUncapped, maxWorkers)
	b.WriteString("  interval: 3\n  healthcheck_timeout: 15\n  prompt_group: \"default\"\n\n")
	b.WriteString("tasks:\n  bootstrap:\n    timeout: 900\n    conclude_timeout: 180\n  reason:\n    timeout: 180\n    max_intents: 6\n  explore:\n    timeout: 7200\n    conclude_timeout: 600\n\n")
	b.WriteString("local:\n  completed_action: keep\n\n")
	if strings.TrimSpace(home) == "" {
		home = "/Users/stacc"
	}
	fmt.Fprintf(&b, "common_env:\n  PI_CODING_AGENT_DIR: %q\n  RPC_URL: \"http://127.0.0.1:18899\"\n  SOLANA_RPC_URL: \"http://127.0.0.1:18899\"\n  BACKUP_RPC_URL: \"https://api.mainnet-beta.solana.com\"\n\n", home+"/.unreal-agent/cairn/pi")
	if len(workers) == 0 {
		b.WriteString("workers: []\n")
	} else {
		b.WriteString("workers:\n")
		for _, w := range workers {
			fmt.Fprintf(&b, "  - name: %q\n    type: %q\n    task_types: [%s]\n    max_running: %d\n    priority: %d\n",
				w.Name, w.Kind, strings.Join(w.TaskTypes, ", "), w.Max, w.Priority)
		}
	}
	// Kept visible to the operator on stdout, not as YAML comments (keeps config parsing simple).
	_ = skipped
	return b.String()
}
