package capabilities

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Subtask is one reassignable unit on the capability/cairn blackboard.
type Subtask struct {
	ID                string    `json:"id"`
	Description       string    `json:"description"`
	Role              string    `json:"role"`
	Status            string    `json:"status"` // open, assigned, in_progress, done
	AssignedHost      string    `json:"assigned_host,omitempty"`
	AssignedTool      string    `json:"assigned_tool,omitempty"`
	AssignedPlan      string    `json:"assigned_plan,omitempty"`
	AssignedPlanState string    `json:"assigned_plan_state,omitempty"`
	AssignedWorker    string    `json:"assigned_worker,omitempty"`
	Score             float64   `json:"score,omitempty"`
	BackupHost        string    `json:"backup_host,omitempty"`
	BackupTool        string    `json:"backup_tool,omitempty"`
	BackupPlan        string    `json:"backup_plan,omitempty"`
	IntentID          string    `json:"intent_id,omitempty"`
	FactID            string    `json:"fact_id,omitempty"`
	Updated           time.Time `json:"updated"`
}

// WIP is a current work-in-progress stream with subtasks.
type WIP struct {
	ID       string    `json:"id"`
	Title    string    `json:"title"`
	Hosts    []string  `json:"hosts,omitempty"` // mac1, mac2, or both
	Priority int       `json:"priority,omitempty"`
	Subtasks []Subtask `json:"subtasks"`
	Updated  time.Time `json:"updated"`
}

// Blackboard is the local fluid-topology assignment ledger.
type Blackboard struct {
	Version   int       `json:"version"`
	Updated   time.Time `json:"updated"`
	Topology  string    `json:"topology"`
	Directive string    `json:"directive,omitempty"`
	WIPs      []WIP     `json:"wips"`
}

func BlackboardPath(home string) string {
	return filepath.Join(home, ".unreal-agent", "blackboard_topology.json")
}

// DefaultBlackboard seeds all current known WIPs across both Macs.
func DefaultBlackboard(now time.Time) Blackboard {
	mk := func(wipID, title string, hosts []string, priority int, subs ...[3]string) WIP {
		w := WIP{ID: wipID, Title: title, Hosts: hosts, Priority: priority, Updated: now}
		for i, s := range subs {
			w.Subtasks = append(w.Subtasks, Subtask{ID: fmt.Sprintf("%s-%02d", wipID, i+1), Description: s[0], Role: s[1], Status: s[2], Updated: now})
		}
		return w
	}
	return Blackboard{Version: 1, Updated: now, Topology: "mesh-blackboard-fluid", Directive: DirectiveSummary, WIPs: []WIP{
		mk("cairn-swarm-self-audit", "First multi-box agent-agnostic Cairn swarm task: audit, review and improve this exact process + implementation", []string{"both"}, 11,
			[3]string{"Review capability registry, plan ledger, OAuth binding and blackboard/Cairn integration for correctness and multi-Mac coverage", "reviewer", "open"},
			[3]string{"Adversarial-test both-Mac routing: missing CLI, waiting/overage plans, stale peer scans, remote dispatch, failover and usage limits", "adversarial", "open"},
			[3]string{"Implement audit fixes for agent-agnostic multi-box Cairn swarm (peer dispatch/assignment, dynamic topology, tests) and verify on both Macs", "coder", "open"},
			[3]string{"Track directive/preferences, keep audit report + plan/usage ledger current, and propose next swarm improvement", "planner", "open"},
		),
		mk("capability-routing", "Capability registry, plan ledger, OAuth sync and dynamic role routing", []string{"both"}, 10,
			[3]string{"Review capability routing scores and multi-subscription plan fallbacks", "reviewer", "open"},
			[3]string{"Adversarial-test routing/failover between Claude, Codex, Grok, pi and local models", "adversarial", "open"},
			[3]string{"Maintain divebar capabilities CLI, peer scan and dispatch topology generation on both Macs", "coder", "open"},
			[3]string{"Keep CLI versions/installs, OAuth-to-plan bindings and usage ledger current", "planner", "open"},
			[3]string{"Bulk-index tools, plans, usage logs and peer inventories", "bulk", "open"},
		),
		mk("local-llm-restoration", "Local LLM endpoints and usage-aware local/gateway routing", []string{"both"}, 9,
			[3]string{"Keep local Qwen3.5-9B endpoints healthy and benchmark short/long prompts on both Macs", "coder", "open"},
			[3]string{"Review local-vs-gateway comparisons and route heavy work to best active plan", "reviewer", "open"},
		),
		mk("iphone-matrix", "Real-iPhone LocalFrontier full model x task e2e matrix", []string{"mac2"}, 8,
			[3]string{"Finish Qwen4, MiniCPM5-15B and Inkling downloads on the real iPhone", "bulk", "open"},
			[3]string{"Run full model x task e2e matrix and compare winners/thermal/memory", "reviewer", "open"},
			[3]string{"Adversarially inspect truncation, failures and Qwen4 claim-to-beat vs 6.0-6.1 exact / 11.1 fast tok/s", "adversarial", "open"},
		),
		mk("skyphone-rails", "SkyPhone/Skydive rails, memory persistence, yield control and phone routing", []string{"both"}, 7,
			[3]string{"Verify rails health, recall across restarts and yield/resume behavior on both Macs", "reviewer", "open"},
			[3]string{"Monitor phone/audio routing, logs and keep-awake on both Macs", "coder", "open"},
			[3]string{"Adversarial-test edge cases: overlap, bad routing, stale memory, browser prefs (Brave default profile)", "adversarial", "open"},
		),
		mk("quant-benchmarks", "TensorFold / FreeToken-metal / llama.cpp quant benchmarks (PR #26-29, TQ1_0)", []string{"both"}, 6,
			[3]string{"Verify FreeToken-metal #26-29 and llama.cpp #35093 review/mergeability status", "researcher", "open"},
			[3]string{"Recheck 8-bit exact head quiet rerun and batch fuse T>=3 drift sweep", "adversarial", "open"},
			[3]string{"Review 8-bit/4-bit/ternary/fused wins vs trades and keep claims evidence-backed", "reviewer", "open"},
		),
	}}
}

func LoadBlackboard(home string) Blackboard {
	now := time.Now()
	path := BlackboardPath(home)
	if data, err := os.ReadFile(path); err == nil {
		var bb Blackboard
		if json.Unmarshal(data, &bb) == nil && len(bb.WIPs) > 0 {
			if bb.Topology == "" {
				bb.Topology = "mesh-blackboard-fluid"
			}
			if bb.Version == 0 {
				bb.Version = 1
			}
			// ensure IDs exist
			for wi := range bb.WIPs {
				for si := range bb.WIPs[wi].Subtasks {
					if bb.WIPs[wi].Subtasks[si].ID == "" {
						bb.WIPs[wi].Subtasks[si].ID = fmt.Sprintf("%s-%02d", bb.WIPs[wi].ID, si+1)
					}
				}
			}
			return bb
		}
	}
	return DefaultBlackboard(now)
}

func SaveBlackboard(home string, bb Blackboard) error {
	bb.Updated = time.Now()
	path := BlackboardPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(bb, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

type hostCandidate struct {
	Host string
	Candidate
}

func candidatePool(st State, role string) []hostCandidate {
	var pool []hostCandidate
	for _, c := range ScoreCandidates(st, role) {
		pool = append(pool, hostCandidate{Host: firstNonEmpty(st.Host, "local"), Candidate: c})
	}
	now := time.Now()
	for host, peer := range st.Peers {
		if !PeerFresh(peer, now) || len(peer.Tools) == 0 {
			continue
		}
		// Build a synthetic state for the peer including peer plans and mirrored ledger statuses.
		pst := State{Host: host, Tools: peer.Tools, Plans: mergePeerPlans(st.Plans, peer.Plans)}
		for _, c := range ScoreCandidates(pst, role) {
			pool = append(pool, hostCandidate{Host: host, Candidate: c})
		}
	}
	// Only assign subtasks to tools that a Cairn dispatcher can actually claim
	// (claudecode/codex/pi/...); apps like Goose have no Cairn worker adapter,
	// so they must never appear as the desired assignee.
	claimable := make([]hostCandidate, 0, len(pool))
	for _, hc := range pool {
		if WorkerKind(hc.Tool) != "" {
			claimable = append(claimable, hc)
		}
	}
	pool = claimable
	sort.SliceStable(pool, func(i, j int) bool {
		// Prefer runnable active candidates; score already captures plan status.
		if pool[i].Score != pool[j].Score {
			return pool[i].Score > pool[j].Score
		}
		if pool[i].Runnable != pool[j].Runnable {
			return pool[i].Runnable
		}
		return pool[i].Host < pool[j].Host
	})
	return pool
}

func mergePeerPlans(local, peer []Plan) []Plan {
	if len(peer) == 0 {
		return local
	}
	// Peer plan snapshots carry its own statuses; prefer peer plans for tools observed on the peer,
	// fill missing tools from local ledger.
	byID := map[string]Plan{}
	for _, p := range local {
		byID[p.ID] = p
	}
	for _, p := range peer {
		byID[p.ID] = p
	}
	out := make([]Plan, 0, len(byID))
	for _, p := range byID {
		out = append(out, p)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Priority > out[j].Priority })
	return out
}

func pickAssignment(pool []hostCandidate) (*hostCandidate, *hostCandidate) {
	var primary, backup *hostCandidate
	for i := range pool {
		c := &pool[i]
		if !c.Runnable {
			continue
		}
		if c.PlanState == StatusOverage || c.PlanState == StatusWaiting || c.PlanState == StatusExhausted || c.PlanState == StatusPaused {
			continue
		}
		if primary == nil {
			primary = c
		} else if backup == nil {
			backup = c
			break
		}
	}
	// If no active runnable candidate, allow overage as fallback.
	if primary == nil {
		for i := range pool {
			if pool[i].Runnable {
				primary = &pool[i]
				break
			}
		}
	}
	return primary, backup
}

// AssignBlackboard routes every open/assigned subtask to the best capable host
// and tool using capability, plan status, usage and role strengths.
func AssignBlackboard(st State, bb *Blackboard) {
	now := time.Now()
	for wi := range bb.WIPs {
		for si := range bb.WIPs[wi].Subtasks {
			sub := &bb.WIPs[wi].Subtasks[si]
			if sub.Status == "done" {
				continue
			}
			if sub.Role == "" {
				sub.Role = "default"
			}
			// Respect host constraints strictly: mac2-only tasks may only be
			// assigned to a fresh mac2 peer, never silently fall back to local.
			pool := candidatePool(st, sub.Role)
			wipHosts := bb.WIPs[wi].Hosts
			localHost := firstNonEmpty(st.Host, "local")
			// Respect host constraints strictly: mac2-only (or any single-host)
			// subtasks may only ever be assigned to a matching fresh host, never
			// silently falling back to the local Mac.
			if len(wipHosts) == 1 && wipHosts[0] != "" && wipHosts[0] != "both" {
				want := wipHosts[0]
				filtered := pool[:0:0]
				for _, hc := range pool {
					if hc.Host == want || (hc.Host == localHost && (want == "mac1" || want == st.Host)) {
						filtered = append(filtered, hc)
					}
				}
				pool = filtered
			}
			primary, backup := pickAssignment(pool)
			if primary == nil {
				sub.AssignedHost, sub.AssignedTool, sub.AssignedPlan, sub.AssignedPlanState, sub.AssignedWorker = "", "", "", "", ""
				sub.Score = 0
				if sub.Status == "" || sub.Status == "assigned" || sub.Status == "in_progress" {
					sub.Status = "open"
				}
				sub.BackupHost, sub.BackupTool, sub.BackupPlan = "", "", ""
				sub.Updated = now
				continue
			}
			if primary != nil {
				sub.AssignedHost = primary.Host
				sub.AssignedTool = primary.Tool
				sub.AssignedPlan = primary.PlanID
				sub.AssignedPlanState = primary.PlanState
				sub.AssignedWorker = WorkerNameForCandidate(primary.Candidate)
				sub.Score = primary.Score
				if sub.Status == "" || sub.Status == "open" {
					sub.Status = "assigned"
				}
			}
			if backup != nil {
				sub.BackupHost = backup.Host
				sub.BackupTool = backup.Tool
				sub.BackupPlan = backup.PlanID
			} else {
				sub.BackupHost = ""
				sub.BackupTool = ""
				sub.BackupPlan = ""
			}
			sub.Updated = now
		}
		bb.WIPs[wi].Updated = now
	}
	bb.Updated = now
}

// WorkerNameForCandidate returns the Cairn worker name for a candidate, if it
// maps to a supported Cairn local worker.
func WorkerNameForCandidate(c Candidate) string {
	if WorkerKind(c.Tool) == "" {
		return ""
	}
	if c.PlanID != "" {
		return c.PlanID
	}
	return c.Tool + "-worker"
}

// FormatBlackboard renders the active WIP assignment ledger.
func FormatBlackboard(bb Blackboard) string {
	var b strings.Builder
	fmt.Fprintf(&b, "topology=%s updated=%s\n", bb.Topology, bb.Updated.Format(time.RFC3339))
	for _, w := range bb.WIPs {
		fmt.Fprintf(&b, "\n[%s] %s  hosts=%s\n", w.ID, w.Title, strings.Join(w.Hosts, "+"))
		for _, s := range w.Subtasks {
			assign := "UNASSIGNED"
			if s.AssignedTool != "" {
				assign = fmt.Sprintf("%s@%s plan=%s worker=%s score=%.1f", s.AssignedTool, firstNonEmpty(s.AssignedHost, "?"), firstNonEmpty(s.AssignedPlan, "-"), firstNonEmpty(s.AssignedWorker, "-"), s.Score)
			}
			backup := ""
			if s.BackupTool != "" {
				backup = fmt.Sprintf(" backup=%s@%s", s.BackupTool, s.BackupHost)
			}
			fmt.Fprintf(&b, "  %-28s [%s] %-9s %s%s\n    %s\n", s.ID, s.Role, s.Status, assign, backup, s.Description)
		}
	}
	return b.String()
}

// RemoteExec runs a shell command on a peer Mac. It uses /tmp/skyremote when
// available (works even when the local passwd/ssh session is broken), else ssh.
func RemoteExec(home, host, cmdline string, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	helper := "/tmp/skyremote"
	if fi, err := os.Stat(helper); err == nil && !fi.IsDir() {
		c := exec.CommandContext(ctx, helper, "exec", host, cmdline)
		c.Env = append(os.Environ(), "HOME="+home)
		out, err := c.CombinedOutput()
		return string(out), err
	}
	args := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=5", "-o", "StrictHostKeyChecking=accept-new"}
	if _, err := os.Stat(filepath.Join(home, ".ssh", "config")); err == nil {
		args = append(args, "-F", filepath.Join(home, ".ssh", "config"))
	}
	args = append(args, host, cmdline)
	c := exec.CommandContext(ctx, "ssh", args...)
	c.Env = append(os.Environ(), "HOME="+home)
	out, err := c.CombinedOutput()
	return string(out), err
}

// ScanPeer runs the remote capability scanner over SSH and stores its peer state.
func ScanPeer(home string, st *State, host string) error {
	cmd := `PATH="$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:$PATH"; if command -v divebar >/dev/null 2>&1; then divebar capabilities scan --json; elif [ -x "$HOME/.local/bin/divebar" ]; then "$HOME/.local/bin/divebar" capabilities scan --json; else echo '{"error":"divebar not installed on peer"}'; fi`
	out, err := RemoteExec(home, host, cmd, 45*time.Second)
	if err != nil {
		if st.Peers == nil {
			st.Peers = map[string]PeerState{}
		}
		st.Peers[host] = PeerState{Host: host, ScannedAt: time.Now(), Error: truncate(err.Error()+" "+out, 240)}
		_ = SaveState(home, *st)
		return fmt.Errorf("peer %s scan: %w (%s)", host, err, truncate(out, 160))
	}
	remote, perr := parsePeerScanOutput(out)
	if perr != nil {
		if st.Peers == nil {
			st.Peers = map[string]PeerState{}
		}
		st.Peers[host] = PeerState{Host: host, ScannedAt: time.Now(), Error: truncate(perr.Error(), 240)}
		_ = SaveState(home, *st)
		return fmt.Errorf("peer %s scan: %w", host, perr)
	}
	if st.Peers == nil {
		st.Peers = map[string]PeerState{}
	}
	st.Peers[host] = PeerState{Host: host, ScannedAt: time.Now(), Tools: remote.Tools, Plans: remote.Plans}
	_ = SaveState(home, *st)
	return nil
}

// parsePeerScanOutput extracts the peer State JSON emitted by the remote
// scanner, ignoring any shell prefix noise and rejecting error envelopes or
// empty snapshots instead of recording them as a valid empty peer.
func parsePeerScanOutput(out string) (State, error) {
	start := strings.Index(out, "{")
	end := strings.LastIndex(out, "}")
	if start < 0 || end <= start {
		return State{}, fmt.Errorf("no JSON in output: %s", truncate(out, 160))
	}
	payload := out[start : end+1]
	var envelope struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal([]byte(payload), &envelope)
	if strings.TrimSpace(envelope.Error) != "" {
		return State{}, fmt.Errorf("%s", truncate(envelope.Error, 240))
	}
	var remote State
	if err := json.Unmarshal([]byte(payload), &remote); err != nil {
		return State{}, fmt.Errorf("invalid remote scan JSON: %w", err)
	}
	if len(remote.Tools) == 0 && len(remote.Plans) == 0 {
		return State{}, fmt.Errorf("peer returned empty capability state")
	}
	return remote, nil
}

// CairnSync creates/updates the Cairn blackboard project for the assigned WIPs.
// Intents are created UNCLAIMED (worker=null) so dispatchers on any host can
// claim them dynamically; previously claimed open intents are released so a
// changed topology fluidly reassigns them. Desired host/tool/plan assignments
// are published as hints and tracked in the local blackboard JSON.
func CairnSync(home, baseURL string, st State, bb *Blackboard) (string, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = "http://127.0.0.1:8099"
	}
	client := &http.Client{Timeout: 12 * time.Second}
	getJSON := func(path string, dst any) error {
		resp, err := client.Get(baseURL + path)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			return fmt.Errorf("GET %s: %s %s", path, resp.Status, strings.TrimSpace(string(b)))
		}
		return json.NewDecoder(resp.Body).Decode(dst)
	}
	sendJSON := func(method, path string, payload any, dst any) (int, error) {
		var body io.Reader
		if payload != nil {
			b, _ := json.Marshal(payload)
			body = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, baseURL+path, body)
		if err != nil {
			return 0, err
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			return resp.StatusCode, fmt.Errorf("%s %s: %s %s", method, path, resp.Status, strings.TrimSpace(string(b)))
		}
		if dst != nil {
			if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
				return resp.StatusCode, err
			}
		}
		return resp.StatusCode, nil
	}
	var projects []struct {
		ID     string `json:"id"`
		Title  string `json:"title"`
		Status string `json:"status"`
	}
	if err := getJSON("/projects", &projects); err != nil {
		return "", err
	}
	const title = "Capability topology — all current WIPs (mac1+mac2)"
	projectID := ""
	for _, p := range projects {
		if p.Title == title {
			projectID = p.ID
			break
		}
	}
	if projectID == "" {
		payload := map[string]any{"title": title, "origin": "divebar capabilities blackboard (both Macs)",
			"goal":              "Reassign and track all current WIP subtasks by role, plan status and remaining usage across both Macs; workers are claimed dynamically by the active capability topology",
			"bootstrap_enabled": false}
		var created struct {
			Project struct {
				ID string `json:"id"`
			} `json:"project"`
			ID string `json:"id"`
		}
		if _, err := sendJSON("POST", "/projects", payload, &created); err != nil {
			return "", err
		}
		projectID = firstNonEmpty(created.Project.ID, created.ID)
		if projectID == "" {
			return "", fmt.Errorf("cairn project create returned no id")
		}
	}
	var detail struct {
		Project struct {
			Status string `json:"status"`
		} `json:"project"`
		Facts []struct {
			ID          string `json:"id"`
			Description string `json:"description"`
		} `json:"facts"`
		Intents []struct {
			ID          string  `json:"id"`
			Description string  `json:"description"`
			Worker      *string `json:"worker"`
			To          *string `json:"to"`
			CompletedAt *string `json:"concluded_at"`
		} `json:"intents"`
		Hints []struct {
			ID      string `json:"id"`
			Content string `json:"content"`
		} `json:"hints"`
	}
	if err := getJSON("/projects/"+projectID, &detail); err != nil {
		return "", err
	}
	existingBySubtask := map[string]int{}
	for i, in := range detail.Intents {
		if strings.HasPrefix(in.Description, "subtask=") {
			fields := strings.Fields(strings.TrimPrefix(in.Description, "subtask="))
			if len(fields) == 0 {
				continue
			}
			key := strings.Trim(fields[0], ":")
			// keep the earliest (original) intent for a subtask
			if _, ok := existingBySubtask[key]; !ok {
				existingBySubtask[key] = i
			}
		}
	}
	// Reflect Cairn progress back onto the blackboard so completed/running
	// subtasks stay tracked in both directions without releasing active claims.
	now := time.Now()
	for wi := range bb.WIPs {
		for si := range bb.WIPs[wi].Subtasks {
			sub := &bb.WIPs[wi].Subtasks[si]
			idx, ok := existingBySubtask[sub.ID]
			if !ok {
				continue
			}
			in := detail.Intents[idx]
			sub.IntentID = in.ID
			concluded := (in.CompletedAt != nil && *in.CompletedAt != "") || (in.To != nil && *in.To != "" && *in.To != "goal")
			switch {
			case concluded:
				sub.Status = "done"
				if in.To != nil {
					sub.FactID = *in.To
				}
			case in.Worker != nil && *in.Worker != "":
				sub.Status = "in_progress"
			case sub.AssignedTool != "":
				sub.Status = "assigned"
			default:
				sub.Status = "open"
			}
			sub.Updated = now
		}
	}
	hasHint := func(substr string) bool {
		for _, h := range detail.Hints {
			if strings.Contains(h.Content, substr) {
				return true
			}
		}
		return false
	}
	if !hasHint("capabilities-directive") {
		_, _ = sendJSON("POST", "/projects/"+projectID+"/hints", map[string]any{
			"content": "capabilities-directive: " + DirectiveSummary + " | Plan ledger: " + strings.ReplaceAll(strings.TrimSpace(FormatPlans(st)), "\n", " ; "),
			"creator": "capability-router",
		}, nil)
	}
	// Assignment snapshot hint (deduped by signature).
	var snap strings.Builder
	for wi := range bb.WIPs {
		for si := range bb.WIPs[wi].Subtasks {
			sub := bb.WIPs[wi].Subtasks[si]
			fmt.Fprintf(&snap, "%s=%s->%s@%s(%s) ", sub.ID, firstNonEmpty(sub.Status, "open"), firstNonEmpty(sub.AssignedTool, "?"), firstNonEmpty(sub.AssignedHost, "?"), firstNonEmpty(sub.AssignedPlan, "-"))
		}
	}
	sum := sha1.Sum([]byte(snap.String()))
	sig := hex.EncodeToString(sum[:6])
	if !hasHint("assign-sig=" + sig) {
		_, _ = sendJSON("POST", "/projects/"+projectID+"/hints", map[string]any{
			"content": "capabilities-assignments assign-sig=" + sig + ": " + strings.TrimSpace(snap.String()),
			"creator": "capability-router",
		}, nil)
	}
	created, reassigned, kept := 0, 0, 0
	for wi := range bb.WIPs {
		for si := range bb.WIPs[wi].Subtasks {
			sub := &bb.WIPs[wi].Subtasks[si]
			desc := fmt.Sprintf("subtask=%s :: [%s] %s :: %s (role=%s desired=%s@%s plan=%s)",
				sub.ID, bb.WIPs[wi].ID, bb.WIPs[wi].Title, sub.Description, sub.Role,
				firstNonEmpty(sub.AssignedTool, "?"), firstNonEmpty(sub.AssignedHost, "?"), firstNonEmpty(sub.AssignedPlan, "-"))
			if idx, ok := existingBySubtask[sub.ID]; ok {
				in := detail.Intents[idx]
				if in.CompletedAt != nil && *in.CompletedAt != "" {
					kept++
					continue
				}
				// Never release an intent that a dispatcher worker has already
				// claimed: it may be actively running. Unclaimed intents are
				// already in the shared pool for whichever active worker is free.
				kept++
				continue
			}
			payload := map[string]any{"from": []string{"origin"}, "description": desc, "creator": "capability-router"}
			if _, err := sendJSON("POST", "/projects/"+projectID+"/intents", payload, nil); err != nil {
				return fmt.Sprintf("cairn %s project=%s created=%d reassigned=%d kept=%d last_error=%v", baseURL, projectID, created, reassigned, kept, err), nil
			}
			created++
		}
	}
	// Every Cairn project launched or synced gets a UAT and an adversarial UAT
	// workflow immediately, in addition to the hourly cairn-uat guard.
	_ = EnsureUATWorkflow(baseURL, projectID, title)
	return fmt.Sprintf("cairn %s project=%s created=%d reassigned=%d kept=%d", baseURL, projectID, created, reassigned, kept), nil
}
