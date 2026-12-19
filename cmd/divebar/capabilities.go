package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/unreallabsai/unreal-agent/internal/cairncfg"
	"github.com/unreallabsai/unreal-agent/internal/capabilities"
	"github.com/unreallabsai/unreal-agent/internal/settings"
)

func capabilitiesCommand(home string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	sub := ""
	if len(args) > 0 {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
		args = args[1:]
	}
	if sub == "" {
		sub = "status"
	}
	switch sub {
	case "status", "list", "ls":
		return capsStatus(home, args, stdout, stderr)
	case "scan", "refresh", "index":
		return capsScan(home, args, stdout, stderr)
	case "plans", "plan":
		return capsPlans(home, args, stdout, stderr)
	case "route", "best", "pick":
		return capsRoute(home, args, stdout, stderr)
	case "run", "exec", "ask":
		return capsRun(home, args, stdin, stdout, stderr)
	case "install", "upgrade", "ensure":
		return capsInstall(home, sub, args, stdout, stderr)
	case "login", "auth":
		return capsLogin(home, args, stdout, stderr)
	case "dispatch", "topology":
		return capsDispatch(home, args, stdout, stderr)
	case "wips", "blackboard", "swarm", "reassign":
		return capsWips(home, args, stdout, stderr)
	case "directive", "track":
		return capsDirective(home, args, stdout, stderr)
	case "help", "-h", "--help":
		printCapsHelp(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "divebar capabilities: unknown subcommand %q\n\n", sub)
		printCapsHelp(stderr)
		return 2
	}
}

func printCapsHelp(w io.Writer) {
	fmt.Fprint(w, `divebar capabilities — index agentic CLIs/apps, manage plans vs usage, route roles

  divebar capabilities [status] [--json]
  divebar capabilities scan [--json] [--remote HOST]
  divebar capabilities plans [list|set|remove] [flags]
  divebar capabilities route [--role reviewer|adversarial|coder|planner|researcher|summarizer|bulk] [--all] [--json]
  divebar capabilities run <role> [--prompt TEXT] [--timeout 5m] [--json]
  divebar capabilities install <tool>
  divebar capabilities upgrade <tool|--all>
  divebar capabilities ensure [--apply]
  divebar capabilities login <tool> [--plan-name ... --account ... --status active --oauth]
  divebar capabilities dispatch [--write] [--yaml] [--server URL] [--no-remote] [--start]
                                                       generate/push dynamic Cairn worker topology from plans/usage
  divebar capabilities wips [list|sync|add] [--both|--remote HOST] [--cairn] [--json]
  divebar capabilities directive

Plan ledger fields: --tool --label --plan-name --account --status active|waiting|overage|exhausted|paused
                   --used N --limit N --unit requests --reset RFC3339|6h --overage --oauth --priority N --note TEXT
Browser preference: always Brave, default profile.
`)
}

func loadCapsState(home string, rescan bool, stderr io.Writer) capabilities.State {
	var st capabilities.State
	var err error
	if rescan {
		st, err = capabilities.Scan(home, os.Getenv, exec.LookPath)
	} else {
		st, err = capabilities.LoadState(home)
		if len(st.Tools) == 0 {
			st, err = capabilities.Scan(home, os.Getenv, exec.LookPath)
		}
	}
	if err != nil && stderr != nil {
		fmt.Fprintf(stderr, "divebar capabilities: %v\n", err)
	}
	return st
}

func capsStatus(home string, args []string, stdout, stderr io.Writer) int {
	jsonOut := false
	rescan := false
	for _, a := range args {
		switch a {
		case "--json":
			jsonOut = true
		case "--scan", "--refresh":
			rescan = true
		}
	}
	st := loadCapsState(home, rescan, stderr)
	if jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(st)
		return 0
	}
	fmt.Fprintf(stdout, "host: %s   state: %s   directive: %s\n", firstNonEmptyCaps(st.Host, "local"), capabilities.StatePath(home), capabilities.DirectivePath(home))
	fmt.Fprintf(stdout, "browser preference: Brave Browser, default profile\n\nTools:\n%s\nPlans:\n%s\n", capabilities.FormatTools(st), capabilities.FormatPlans(st))
	if len(st.Peers) > 0 {
		fmt.Fprintln(stdout, "Peers:")
		for host, peer := range st.Peers {
			if peer.Error != "" {
				fmt.Fprintf(stdout, "  %-12s ERROR %s\n", host, peer.Error)
				continue
			}
			stale := ""
			if !peer.ScannedAt.IsZero() && time.Since(peer.ScannedAt) > 30*time.Minute {
				stale = " STALE"
			}
			fmt.Fprintf(stdout, "  %-12s tools=%d plans=%d scanned=%s%s\n", host, len(peer.Tools), len(peer.Plans), peer.ScannedAt.Format(time.RFC3339), stale)
		}
		fmt.Fprintln(stdout)
	}
	fmt.Fprintln(stdout, "Role routing (top candidate):")
	for _, role := range capabilities.RoleNames {
		dec := capabilities.Decide(st, role)
		pick := "(none runnable)"
		if dec.Chosen != nil {
			pick = fmt.Sprintf("%s plan=%s state=%s score=%.1f", dec.Chosen.Tool, firstNonEmptyCaps(dec.Chosen.PlanID, "-"), firstNonEmptyCaps(dec.Chosen.PlanState, "-"), dec.Chosen.Score)
		}
		fmt.Fprintf(stdout, "  %-12s -> %s\n", role, pick)
	}
	return 0
}

func capsScan(home string, args []string, stdout, stderr io.Writer) int {
	jsonOut := false
	remote := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--json":
			jsonOut = true
		case "--remote":
			if i+1 < len(args) {
				remote = args[i+1]
				i++
			}
		default:
			if strings.HasPrefix(args[i], "--remote=") {
				remote = strings.TrimPrefix(args[i], "--remote=")
			}
		}
	}
	st, err := capabilities.Scan(home, os.Getenv, exec.LookPath)
	if err != nil {
		fmt.Fprintf(stderr, "divebar capabilities: scan: %v\n", err)
		return 1
	}
	if remote != "" {
		if err := capabilities.ScanPeer(home, &st, remote); err != nil {
			fmt.Fprintf(stderr, "divebar capabilities: peer %s: %v\n", remote, err)
		}
	}
	if jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(st)
		return 0
	}
	fmt.Fprintf(stdout, "scanned host=%s tools=%d plans=%d\n%s\n%s", firstNonEmptyCaps(st.Host, "local"), len(st.Tools), len(st.Plans), capabilities.FormatTools(st), capabilities.FormatPlans(st))
	if remote != "" {
		if peer, ok := st.Peers[remote]; ok {
			if peer.Error != "" {
				fmt.Fprintf(stdout, "peer %s error: %s\n", remote, peer.Error)
			} else {
				fmt.Fprintf(stdout, "peer %s tools=%d plans=%d\n", remote, len(peer.Tools), len(peer.Plans))
			}
		}
	}
	return 0
}

func capsPlans(home string, args []string, stdout, stderr io.Writer) int {
	action := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action = strings.ToLower(args[0])
		args = args[1:]
	}
	st := loadCapsState(home, false, stderr)
	switch action {
	case "list", "ls", "show":
		jsonOut := len(args) > 0 && args[0] == "--json"
		if jsonOut {
			b, _ := json.MarshalIndent(st.Plans, "", "  ")
			fmt.Fprintln(stdout, string(b))
			return 0
		}
		fmt.Fprint(stdout, capabilities.FormatPlans(st))
		return 0
	case "remove", "rm", "delete":
		if len(args) == 0 {
			fmt.Fprintln(stderr, "usage: divebar capabilities plans remove <id>")
			return 2
		}
		if capabilities.RemovePlan(&st, args[0]) {
			_ = capabilities.SaveState(home, st)
			fmt.Fprintf(stdout, "removed plan %s\n", args[0])
			return 0
		}
		fmt.Fprintf(stderr, "plan %s not found\n", args[0])
		return 1
	case "set", "add", "update":
		fs := flag.NewFlagSet("plans set", flag.ContinueOnError)
		fs.SetOutput(stderr)
		id := fs.String("id", "", "plan id")
		tool := fs.String("tool", "", "tool id")
		label := fs.String("label", "", "label")
		planName := fs.String("plan-name", "", "plan name")
		account := fs.String("account", "", "account/email")
		status := fs.String("status", "", "active|waiting|overage|exhausted|paused|reset_today")
		used := fs.Float64("used", 0, "used units")
		limit := fs.Float64("limit", 0, "limit units")
		unit := fs.String("unit", "", "usage unit")
		reset := fs.String("reset", "", "RFC3339 or duration like 6h/24h")
		overage := fs.Bool("overage", false, "plan is in overage")
		oauth := fs.Bool("oauth", false, "plan is OAuth-backed")
		priority := fs.Int("priority", 0, "routing priority (higher first)")
		costTier := fs.String("cost-tier", "", "cheap|subscription|overage")
		note := fs.String("note", "", "notes")
		if err := fs.Parse(args); err != nil {
			return 2
		}
		explicit := map[string]bool{}
		fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
		if fs.NArg() > 0 && *id == "" {
			*id = fs.Arg(0)
		}
		if *id == "" && *tool != "" {
			*id = *tool + "-" + *planName
		}
		if *id == "" {
			fmt.Fprintln(stderr, "plans set needs --id or --tool")
			return 2
		}
		patch := capabilities.PlanPatch{}
		if explicit["tool"] {
			patch.Tool = tool
		}
		if explicit["label"] {
			patch.Label = label
		}
		if explicit["plan-name"] {
			patch.PlanName = planName
		}
		if explicit["account"] {
			patch.Account = account
		}
		if explicit["used"] {
			patch.Used = used
		}
		if explicit["limit"] {
			patch.Limit = limit
		}
		if explicit["unit"] {
			patch.Unit = unit
		}
		if explicit["oauth"] {
			patch.OAuth = oauth
		}
		if explicit["priority"] {
			patch.Priority = priority
		}
		if explicit["cost-tier"] {
			patch.CostTier = costTier
		}
		if explicit["note"] {
			patch.Notes = note
		}
		source := "cli"
		patch.Source = &source
		statusVal := strings.ToLower(strings.TrimSpace(*status))
		if explicit["status"] {
			if statusVal == "reset_today" {
				statusVal = capabilities.StatusActive
				if !explicit["used"] {
					zero := 0.0
					patch.Used = &zero
				}
				if !explicit["overage"] {
					f := false
					patch.Overage = &f
				}
				if !explicit["note"] {
					noteVal := "usage reset today"
					patch.Notes = &noteVal
				}
				var clearReset *time.Time
				patch.ResetAt = &clearReset
			} else {
				patch.Status = &statusVal
				if statusVal != capabilities.StatusOverage && !explicit["overage"] {
					f := false
					patch.Overage = &f
				}
			}
		}
		if explicit["overage"] {
			patch.Overage = overage
		}
		if explicit["reset"] {
			if strings.TrimSpace(*reset) == "" {
				var clear *time.Time
				patch.ResetAt = &clear
			} else if d, err := time.ParseDuration(*reset); err == nil {
				rp := time.Now().Add(d)
				rpp := &rp
				patch.ResetAt = &rpp
			} else if t, err := time.Parse(time.RFC3339, *reset); err == nil {
				rp := t
				rpp := &rp
				patch.ResetAt = &rpp
			} else {
				fmt.Fprintf(stderr, "bad --reset %q (use RFC3339 or Go duration like 6h)\n", *reset)
				return 2
			}
		}
		plan := capabilities.UpsertPlanFields(&st, *id, patch)
		_ = capabilities.SaveState(home, st)
		fmt.Fprintf(stdout, "plan %s saved\n", plan.ID)
		return 0
	case "sync":
		st, err := capabilities.Scan(home, os.Getenv, exec.LookPath)
		if err != nil {
			fmt.Fprintf(stderr, "divebar capabilities: %v\n", err)
			return 1
		}
		fmt.Fprint(stdout, capabilities.FormatPlans(st))
		return 0
	default:
		fmt.Fprintf(stderr, "unknown plans action %q\n", action)
		return 2
	}
}

func capsRoute(home string, args []string, stdout, stderr io.Writer) int {
	role := "default"
	jsonOut := false
	all := false
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--json":
			jsonOut = true
		case args[i] == "--all":
			all = true
		case args[i] == "--role" && i+1 < len(args):
			role = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--role="):
			role = strings.TrimPrefix(args[i], "--role=")
		case !strings.HasPrefix(args[i], "-"):
			role = args[i]
		}
	}
	st := loadCapsState(home, false, stderr)
	dec := capabilities.Decide(st, role)
	if jsonOut {
		b, _ := json.MarshalIndent(dec, "", "  ")
		fmt.Fprintln(stdout, string(b))
		return 0
	}
	fmt.Fprint(stdout, capabilities.FormatRoute(dec, all))
	return 0
}

func capsRun(home string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	role := "default"
	prompt := ""
	timeout := 5 * time.Minute
	jsonOut := false
	fs := flag.NewFlagSet("capabilities run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&prompt, "prompt", "", "prompt text (or read stdin)")
	fs.DurationVar(&timeout, "timeout", 5*time.Minute, "per-tool timeout")
	fs.BoolVar(&jsonOut, "json", false, "json output")
	// allow role before flags: capabilities run reviewer --prompt ...
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		role = args[0]
		args = args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if prompt == "" && fs.NArg() > 0 {
		prompt = strings.Join(fs.Args(), " ")
	}
	if strings.TrimSpace(prompt) == "" {
		b, _ := io.ReadAll(io.LimitReader(stdin, 2<<20))
		prompt = strings.TrimSpace(string(b))
	}
	if prompt == "" {
		fmt.Fprintln(stderr, "usage: divebar capabilities run <role> --prompt TEXT (or pipe stdin)")
		return 2
	}
	st := loadCapsState(home, false, stderr)
	res, err := capabilities.RunRole(context.Background(), home, &st, role, prompt, timeout)
	if err != nil {
		if jsonOut {
			b, _ := json.Marshal(map[string]any{"ok": false, "role": role, "error": err.Error()})
			fmt.Fprintln(stdout, string(b))
		} else {
			fmt.Fprintf(stderr, "divebar capabilities run: %v\n", err)
		}
		return 1
	}
	if jsonOut {
		b, _ := json.MarshalIndent(map[string]any{"ok": true, "role": res.Role, "tool": res.Tool, "plan": res.PlanID, "latency_ms": res.LatencyMs, "attempts": res.Attempts, "output": res.Output}, "", "  ")
		fmt.Fprintln(stdout, string(b))
		return 0
	}
	fmt.Fprintf(stdout, "role=%s tool=%s plan=%s latency_ms=%d attempts=%d\n%s\n", res.Role, res.Tool, firstNonEmptyCaps(res.PlanID, "-"), res.LatencyMs, res.Attempts, res.Output)
	return 0
}

func capsInstall(home, sub string, args []string, stdout, stderr io.Writer) int {
	if sub == "ensure" {
		apply := false
		for _, a := range args {
			if a == "--apply" {
				apply = true
			}
		}
		st := loadCapsState(home, true, stderr)
		fmt.Fprintln(stdout, "Missing/non-runnable priority tools and install/upgrade actions:")
		for _, spec := range capabilities.Specs() {
			ts := st.Tools[spec.ID]
			if ts.Present && ts.Auth.Configured {
				continue
			}
			action := ""
			if !ts.Present {
				action = firstNonEmptyCaps(spec.InstallCmd, "(no install command)")
			} else if !ts.Auth.Configured {
				action = "login: " + firstNonEmptyCaps(spec.LoginHint, "authenticate CLI")
			}
			fmt.Fprintf(stdout, "  %-14s %-11s %s\n", spec.ID, ts.Health, action)
			if apply && !ts.Present && spec.InstallCmd != "" {
				cmdstr, out, err := capabilities.InstallOrUpgrade(context.Background(), home, &st, spec.ID, false, 5*time.Minute)
				if err != nil {
					fmt.Fprintf(stderr, "  FAILED %s: %v\n%s\n", cmdstr, err, truncateCaps(out, 400))
				} else {
					fmt.Fprintf(stdout, "  INSTALLED %s via %s\n", spec.ID, cmdstr)
				}
			}
		}
		return 0
	}
	upgradeAll := false
	for _, a := range args {
		if a == "--all" {
			upgradeAll = true
		}
	}
	st := loadCapsState(home, true, stderr)
	var ids []string
	if upgradeAll {
		for _, spec := range capabilities.Specs() {
			if st.Tools[spec.ID].Present && spec.UpgradeCmd != "" {
				ids = append(ids, spec.ID)
			}
		}
	} else {
		if len(args) == 0 {
			fmt.Fprintf(stderr, "usage: divebar capabilities %s <tool>|--all\n", sub)
			return 2
		}
		ids = []string{args[0]}
	}
	code := 0
	for _, id := range ids {
		cmdstr, out, err := capabilities.InstallOrUpgrade(context.Background(), home, &st, id, sub == "upgrade", 5*time.Minute)
		if err != nil {
			code = 1
			fmt.Fprintf(stderr, "%s %s FAILED (%v): %s\n%s\n", sub, id, err, cmdstr, truncateCaps(out, 800))
			continue
		}
		fmt.Fprintf(stdout, "%s %s ok: %s\n%s\n", sub, id, cmdstr, truncateCaps(out, 800))
	}
	return code
}

func capsLogin(home string, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(stderr, "usage: divebar capabilities login <tool> [--plan-name ... --account ... --status active --oauth]")
		return 2
	}
	id := args[0]
	rest := args[1:]
	fs := flag.NewFlagSet("capabilities login", flag.ContinueOnError)
	fs.SetOutput(stderr)
	planName := fs.String("plan-name", "", "plan name to log against")
	account := fs.String("account", "", "account/email to log against")
	status := fs.String("status", "active", "plan status after login")
	oauth := fs.Bool("oauth", true, "OAuth plan")
	note := fs.String("note", "", "notes")
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	st, err := capabilities.Scan(home, os.Getenv, exec.LookPath)
	if err != nil {
		fmt.Fprintf(stderr, "divebar capabilities: %v\n", err)
		return 1
	}
	ts, ok := st.Tools[id]
	if !ok {
		fmt.Fprintf(stderr, "unknown tool %q (see: divebar capabilities)\n", id)
		return 2
	}
	fmt.Fprintf(stdout, "tool=%s label=%s present=%v health=%s\n", id, ts.Label, ts.Present, ts.Health)
	if ts.Auth.Configured {
		fmt.Fprintf(stdout, "detected auth: source=%s mode=%s plan=%s account=%s\n", ts.Auth.Source, firstNonEmptyCaps(ts.Auth.AuthMode, "-"), firstNonEmptyCaps(ts.Auth.Plan, "-"), maskCaps(ts.Auth.Account))
	} else {
		fmt.Fprintf(stdout, "no active auth detected (%s)\n", ts.Auth.Source)
	}
	if ts.LoginHint != "" {
		fmt.Fprintf(stdout, "login/setup: %s\n", ts.LoginHint)
	}
	if *planName != "" || *account != "" {
		// bind OAuth/account to plan ledger
		pid := id + "-" + *planName
		if *planName == "" {
			pid = id + "-oauth"
		}
		p := capabilities.Plan{ID: pid, Tool: id, Label: ts.Label, PlanName: *planName, Account: *account, Status: *status, OAuth: *oauth, Notes: *note, Source: "cli login"}
		capabilities.UpsertPlan(&st, p)
		if err := capabilities.SaveState(home, st); err != nil {
			fmt.Fprintf(stderr, "save plan: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "logged %s to plan ledger as %s (status=%s, oauth=%v)\n", id, pid, *status, *oauth)
	}
	return 0
}

func capsDispatch(home string, args []string, stdout, stderr io.Writer) int {
	write := false
	showYAML := false
	noRemote := false
	start := false
	serverOverride := ""
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--write", args[i] == "-w":
			write = true
		case args[i] == "--yaml":
			showYAML = true
		case args[i] == "--no-remote":
			noRemote = true
		case args[i] == "--start":
			start = true
		case args[i] == "--server" && i+1 < len(args):
			serverOverride = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--server="):
			serverOverride = strings.TrimPrefix(args[i], "--server=")
		}
	}
	st := loadCapsState(home, true, stderr)
	var cfg settings.Settings
	var rt cairncfg.Runtime
	serverURL := "http://127.0.0.1:8099"
	if loaded, err := settings.LoadOrMigrate(home); err == nil {
		cfg = loaded
		if resolved, err := cairncfg.Sync(home, cfg); err == nil {
			rt = resolved
			serverURL = rt.ServerURL
		}
	}
	if serverOverride != "" {
		serverURL = serverOverride
	}
	// For a write/dispatch pass, refresh known peer inventories first so stale
	// or missing peer snapshots never drive assignment or remote dispatch.
	if write && !noRemote {
		for _, host := range capsPeerHosts(st, cfg) {
			if err := capabilities.ScanPeer(home, &st, host); err != nil {
				fmt.Fprintf(stderr, "peer %s scan: %v\n", host, err)
			}
		}
	}
	workers, skipped := capabilities.PlanDispatch(st)
	if write && len(workers) == 0 {
		fmt.Fprintln(stderr, "divebar capabilities dispatch: no active runnable Cairn workers (check login/plans with: divebar capabilities)")
		return 1
	}
	yaml := capabilities.RenderDispatchYAML(st, serverURL, home, workers, skipped)
	fmt.Fprintf(stdout, "dynamic dispatch topology: workers=%d skipped=%d server=%s\n", len(workers), len(skipped), serverURL)
	for _, w := range workers {
		fmt.Fprintf(stdout, "  worker=%-22s type=%-10s tool=%-8s score=%.1f priority=%d\n", w.Name, w.Kind, w.Tool, w.Score, w.Priority)
	}
	for _, sk := range skipped {
		fmt.Fprintf(stdout, "  skipped=%-14s plan=%s state=%s reason=not active/runnable\n", sk.Tool, firstNonEmptyCaps(sk.PlanID, "-"), firstNonEmptyCaps(sk.PlanState, "-"))
	}
	code := 0
	if write {
		path := filepath.Join(home, ".unreal-agent", "cairn", "dispatch.yaml")
		if rt.DispatchPath != "" {
			path = rt.DispatchPath
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			fmt.Fprintf(stderr, "divebar capabilities: %v\n", err)
			return 1
		}
		old, _ := os.ReadFile(path)
		changed := string(old) != yaml
		wasRunning := cairnDispatcherRunning(home)
		if changed && wasRunning {
			stopCairnDispatcher(home, rt)
			fmt.Fprintln(stdout, "dispatcher restarting for changed topology")
		}
		if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
			fmt.Fprintf(stderr, "divebar capabilities: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "wrote %s\n", path)
		if start || (changed && wasRunning) {
			if err := ensureCairnDispatcher(home, cfg, rt); err != nil {
				fmt.Fprintf(stderr, "dispatcher: %v\n", err)
				return 1
			}
			fmt.Fprintf(stdout, "dispatcher running config=%s pidfile=%s\n", path, filepath.Join(home, ".unreal-agent", "cairn", "dispatcher.pid"))
		}
		if !noRemote {
			if err := writeRemoteDispatch(home, st, serverURL, stdout, stderr); err != nil {
				fmt.Fprintf(stderr, "peer dispatch: %v\n", err)
				code = 1
			}
		}
	}
	if showYAML || !write {
		fmt.Fprintln(stdout, yaml)
	}
	return code
}

func writeRemoteDispatch(home string, st capabilities.State, serverURL string, stdout, stderr io.Writer) error {
	// Push dynamic dispatch.yaml + start dispatcher on fresh SSH peers. The remote
	// command regenerates its topology from its own scanned plans/tools, and is
	// pinned to the same central Cairn server URL.
	if len(st.Peers) == 0 {
		return nil
	}
	hosts := make([]string, 0, len(st.Peers))
	for host := range st.Peers {
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	var firstErr error
	for _, host := range hosts {
		peer := st.Peers[host]
		if peer.Error != "" {
			if firstErr == nil {
				firstErr = fmt.Errorf("peer %s skipped: %s", host, truncateCaps(peer.Error, 120))
			}
			continue
		}
		if !peer.ScannedAt.IsZero() && time.Since(peer.ScannedAt) > 30*time.Minute {
			if firstErr == nil {
				firstErr = fmt.Errorf("peer %s skipped: stale scan (%s)", host, peer.ScannedAt.Format(time.RFC3339))
			}
			continue
		}
		remoteArgs := "--write --no-remote --start"
		if strings.TrimSpace(serverURL) != "" {
			remoteArgs += " --server " + shellQuoteCaps(serverURL)
		}
		cmd := fmt.Sprintf(`set -o pipefail; export PATH="$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:/Users/stacc/.nvm/versions/node/v24.11.1/bin:/usr/bin:/bin:$PATH"; divebar capabilities dispatch %s 2>&1 | head -30`, remoteArgs)
		out, err := capabilities.RemoteExec(home, host, cmd, 60*time.Second)
		if err == nil && (!strings.Contains(out, "wrote ") || !strings.Contains(out, "dispatcher running")) {
			err = fmt.Errorf("remote dispatch did not confirm write+start")
		}
		if err != nil {
			fmt.Fprintf(stderr, "  %s: %v %s\n", host, err, truncateCaps(out, 300))
			if firstErr == nil {
				firstErr = fmt.Errorf("peer %s dispatch: %w", host, err)
			}
			continue
		}
		fmt.Fprintf(stdout, "  pushed dynamic dispatch on %s: %s\n", host, truncateCaps(strings.Join(strings.Fields(out), " | "), 300))
	}
	return firstErr
}

func capsWips(home string, args []string, stdout, stderr io.Writer) int {
	action := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action = strings.ToLower(args[0])
		args = args[1:]
	}
	jsonOut := false
	cairn := false
	both := true
	remoteHost := ""
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--json":
			jsonOut = true
		case args[i] == "--cairn":
			cairn = true
		case args[i] == "--local-only":
			both = false
		case args[i] == "--both":
			both = true
		case args[i] == "--remote" && i+1 < len(args):
			remoteHost = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--remote="):
			remoteHost = strings.TrimPrefix(args[i], "--remote=")
		}
	}
	bb := capabilities.LoadBlackboard(home)
	switch action {
	case "list", "ls", "show":
		if jsonOut {
			b, _ := json.MarshalIndent(bb, "", "  ")
			fmt.Fprintln(stdout, string(b))
			return 0
		}
		fmt.Fprint(stdout, capabilities.FormatBlackboard(bb))
		return 0
	case "add":
		// wips add <title> --role role? simple: add a WIP+review subtask
		title := strings.TrimSpace(strings.Join(args, " "))
		if title == "" {
			fmt.Fprintln(stderr, "usage: divebar capabilities wips add <title>")
			return 2
		}
		id := fmt.Sprintf("wip-%d", len(bb.WIPs)+1)
		bb.WIPs = append(bb.WIPs, capabilities.WIP{ID: id, Title: title, Hosts: []string{"both"}, Updated: time.Now(), Subtasks: []capabilities.Subtask{
			{ID: id + "-01", Description: "Review and plan: " + title, Role: "planner", Status: "open", Updated: time.Now()},
			{ID: id + "-02", Description: "Implement/test: " + title, Role: "coder", Status: "open", Updated: time.Now()},
		}})
		_ = capabilities.SaveBlackboard(home, bb)
		fmt.Fprint(stdout, capabilities.FormatBlackboard(bb))
		return 0
	case "sync", "assign", "reassign":
		st := loadCapsState(home, true, stderr)
		hosts := []string{}
		cfg, _ := settings.LoadOrMigrate(home)
		if remoteHost != "" {
			hosts = append(hosts, remoteHost)
		} else if both {
			// Refresh every known peer (plus configured remotes) so assignments
			// use fresh peer snapshots on both Macs.
			hosts = capsPeerHosts(st, cfg)
		}
		for _, host := range hosts {
			if err := capabilities.ScanPeer(home, &st, host); err != nil {
				fmt.Fprintf(stderr, "peer %s: %v\n", host, err)
			}
		}
		capabilities.AssignBlackboard(st, &bb)
		if err := capabilities.SaveBlackboard(home, bb); err != nil {
			fmt.Fprintf(stderr, "divebar capabilities: %v\n", err)
			return 1
		}
		cairnMsg := ""
		if cairn {
			// Write dynamic dispatch topology first (server + local dispatcher worker
			// selection comes from current plans/usage), push it to peers, then make
			// sure the Cairn server and dispatchers are running before syncing intents.
			// A peer dispatch failure must not prevent the central Cairn sync.
			var msgs []string
			if err := writeDynamicDispatchForState(home, st, stdout, stderr); err != nil {
				msgs = append(msgs, "dispatch: "+err.Error())
			}
			serverURL, err := ensureCairnServer(home)
			if err != nil {
				msgs = append(msgs, "cairn: "+err.Error())
			} else {
				msg, err := capabilities.CairnSync(home, serverURL, st, &bb)
				if err != nil {
					msgs = append(msgs, "cairn: "+err.Error())
				} else {
					msgs = append(msgs, msg)
				}
				_ = capabilities.SaveBlackboard(home, bb)
			}
			cairnMsg = strings.Join(msgs, "; ")
		}
		if jsonOut {
			b, _ := json.MarshalIndent(bb, "", "  ")
			fmt.Fprintln(stdout, string(b))
			if cairnMsg != "" {
				fmt.Fprintln(stderr, cairnMsg)
			}
			return 0
		}
		fmt.Fprint(stdout, capabilities.FormatBlackboard(bb))
		if cairnMsg != "" {
			fmt.Fprintln(stdout, "\n"+cairnMsg)
		}
		return 0
	default:
		fmt.Fprintf(stderr, "unknown wips action %q (use list|sync|add)\n", action)
		return 2
	}
}

func writeDynamicDispatchForState(home string, st capabilities.State, stdout, stderr io.Writer) error {
	cfg, err := settings.LoadOrMigrate(home)
	if err != nil {
		return err
	}
	rt, err := cairncfg.Sync(home, cfg)
	if err != nil {
		return err
	}
	workers, skipped := capabilities.PlanDispatch(st)
	if len(workers) == 0 {
		return fmt.Errorf("no active runnable Cairn workers (check login/plans with: divebar capabilities)")
	}
	yaml := capabilities.RenderDispatchYAML(st, rt.ServerURL, home, workers, skipped)
	if err := os.MkdirAll(filepath.Dir(rt.DispatchPath), 0o755); err != nil {
		return err
	}
	old, _ := os.ReadFile(rt.DispatchPath)
	changed := string(old) != yaml
	wasRunning := cairnDispatcherRunning(home)
	if changed && wasRunning {
		stopCairnDispatcher(home, rt)
		fmt.Fprintln(stdout, "local dispatcher stopped for topology change (restarting)")
	}
	if err := os.WriteFile(rt.DispatchPath, []byte(yaml), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "dynamic dispatch: workers=%d skipped=%d server=%s path=%s changed=%v\n", len(workers), len(skipped), rt.ServerURL, rt.DispatchPath, changed)
	for _, w := range workers {
		fmt.Fprintf(stdout, "  worker=%-22s type=%-10s tool=%s score=%.1f\n", w.Name, w.Kind, w.Tool, w.Score)
	}
	if changed && wasRunning {
		if err := ensureCairnDispatcher(home, cfg, rt); err != nil {
			return fmt.Errorf("restart dispatcher: %w", err)
		}
		fmt.Fprintf(stdout, "local dispatcher restarted path=%s\n", rt.DispatchPath)
	}
	if err := writeRemoteDispatch(home, st, rt.ServerURL, stdout, stderr); err != nil {
		fmt.Fprintf(stderr, "peer dispatch: %v\n", err)
		return err
	}
	return nil
}

func cairnExecPATH(home string) string {
	parts := []string{
		filepath.Join(home, ".local", "bin"),
		"/opt/homebrew/bin", "/usr/local/bin",
		filepath.Join(home, ".bun", "bin"),
	}
	if matches, _ := filepath.Glob(filepath.Join(home, ".nvm", "versions", "node", "*", "bin")); len(matches) > 0 {
		parts = append(parts, matches[len(matches)-1])
	}
	parts = append(parts, "/usr/bin", "/bin", "/usr/sbin", "/sbin")
	if cur := os.Getenv("PATH"); cur != "" {
		parts = append(parts, cur)
	}
	return strings.Join(parts, ":")
}

func stopCairnDispatcher(home string, rt cairncfg.Runtime) {
	pidPath := filepath.Join(home, ".unreal-agent", "cairn", "dispatcher.pid")
	data, _ := os.ReadFile(pidPath)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	if pid > 0 && processAlive(pid) {
		// Dispatchers are started detached with Setsid, so the process group id
		// equals the pid and includes worker children. Signal the group directly
		// (pkill depends on sysmond, which is unavailable in Mac1's session).
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		_ = syscall.Kill(pid, syscall.SIGTERM)
		deadline := time.Now().Add(2500 * time.Millisecond)
		for time.Now().Before(deadline) && processAlive(pid) {
			time.Sleep(150 * time.Millisecond)
		}
		if processAlive(pid) {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	_ = os.Remove(pidPath)
}

func ensureCairnDispatcher(home string, cfg settings.Settings, rt cairncfg.Runtime) error {
	if cairnDispatcherRunning(home) {
		return nil
	}
	cairnDir := cfg.ResolveCairnDir(home)
	if cairnDir == "" {
		return fmt.Errorf("cairn dir not found")
	}
	pathEnv := cairnExecPATH(home)
	if rt.DispatchPath == "" {
		rt.DispatchPath = filepath.Join(home, ".unreal-agent", "cairn", "dispatch.yaml")
	}
	if rt.DispatcherLog == "" {
		rt.DispatcherLog = filepath.Join(home, ".unreal-agent", "logs", "cairn-dispatcher.log")
	}
	_ = os.MkdirAll(filepath.Dir(rt.DispatcherLog), 0o755)
	logFile, err := os.OpenFile(rt.DispatcherLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	var cmd *exec.Cmd
	if venvCairn := filepath.Join(cairnDir, ".venv", "bin", "cairn"); isExecutable(venvCairn) {
		cmd = exec.Command(venvCairn, "dispatch", "--config", rt.DispatchPath)
	} else {
		uv, lerr := exec.LookPath("uv")
		if lerr != nil {
			for _, dir := range strings.Split(pathEnv, ":") {
				cand := filepath.Join(dir, "uv")
				if isExecutable(cand) {
					uv, lerr = cand, nil
					break
				}
			}
		}
		if lerr != nil || uv == "" {
			logFile.Close()
			return fmt.Errorf("cairn venv and uv not found")
		}
		cmd = exec.Command(uv, "run", "--project", cairnDir, "cairn", "dispatch", "--config", rt.DispatchPath)
	}
	cmd.Dir = cairnDir
	cmd.Env = append(os.Environ(), "PATH="+pathEnv, "HOME="+home)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	detach(cmd)
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return fmt.Errorf("start dispatcher: %w", err)
	}
	_ = os.WriteFile(filepath.Join(home, ".unreal-agent", "cairn", "dispatcher.pid"), []byte(fmt.Sprintf("%d\n", cmd.Process.Pid)), 0o644)
	logFile.Close()
	return nil
}

func ensureCairnServer(home string) (string, error) {
	cfg, err := settings.LoadOrMigrate(home)
	if err != nil {
		return "", err
	}
	rt, err := cairncfg.Sync(home, cfg)
	if err != nil {
		return "", err
	}
	healthy := func() bool {
		c := &http.Client{Timeout: 2 * time.Second}
		resp, err := c.Get(rt.ServerURL + "/projects")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode < 300
	}
	if healthy() {
		if err := ensureCairnDispatcher(home, cfg, rt); err != nil {
			return rt.ServerURL, fmt.Errorf("dispatcher: %w", err)
		}
		return rt.ServerURL, nil
	}
	cairnDir := cfg.ResolveCairnDir(home)
	if cairnDir == "" {
		return "", fmt.Errorf("cairn server not running and no cairn dir")
	}
	_ = os.MkdirAll(filepath.Dir(rt.ServerLog), 0o755)
	logFile, _ := os.OpenFile(rt.ServerLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if logFile != nil {
		defer logFile.Close()
	}
	serveArgs := []string{"serve", "--host", "127.0.0.1", "--port", fmt.Sprint(rt.Port), "--db-path", rt.DBPath, "--no-access-log"}
	var cmd *exec.Cmd
	if venvCairn := filepath.Join(cairnDir, ".venv", "bin", "cairn"); isExecutable(venvCairn) {
		cmd = exec.Command(venvCairn, serveArgs...)
	} else {
		uv, lerr := exec.LookPath("uv")
		if lerr != nil {
			for _, dir := range strings.Split(cairnExecPATH(home), ":") {
				cand := filepath.Join(dir, "uv")
				if isExecutable(cand) {
					uv, lerr = cand, nil
					break
				}
			}
		}
		if lerr != nil || uv == "" {
			return "", fmt.Errorf("cairn server not running and uv missing")
		}
		uvArgs := append([]string{"run", "--project", cairnDir, "cairn"}, serveArgs...)
		cmd = exec.Command(uv, uvArgs...)
	}
	cmd.Dir = cairnDir
	cmd.Env = append(os.Environ(), "PATH="+cairnExecPATH(home), "HOME="+home)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start cairn server: %w", err)
	}
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(500 * time.Millisecond)
		if healthy() {
			if err := ensureCairnDispatcher(home, cfg, rt); err != nil {
				return rt.ServerURL, fmt.Errorf("dispatcher: %w", err)
			}
			return rt.ServerURL, nil
		}
	}
	return "", fmt.Errorf("cairn server did not become healthy; see %s", rt.ServerLog)
}

func capsDirective(home string, args []string, stdout, stderr io.Writer) int {
	if _, err := capabilities.Scan(home, os.Getenv, exec.LookPath); err != nil {
		fmt.Fprintf(stderr, "divebar capabilities: %v\n", err)
	}
	path := capabilities.DirectivePath(home)
	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(stderr, "divebar capabilities: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "tracked at:", path)
	fmt.Fprintln(stdout, "state:", capabilities.StatePath(home))
	fmt.Fprintln(stdout, "blackboard:", capabilities.BlackboardPath(home))
	fmt.Fprintln(stdout, string(data))
	return 0
}

func isExecutable(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0
}

func capsPeerHosts(st capabilities.State, cfg settings.Settings) []string {
	seen := map[string]bool{}
	var hosts []string
	add := func(h string) {
		h = strings.TrimSpace(h)
		if h == "" || seen[h] {
			return
		}
		seen[h] = true
		hosts = append(hosts, h)
	}
	for h := range st.Peers {
		add(h)
	}
	for _, r := range cfg.Remotes {
		add(r.Target())
	}
	sort.Strings(hosts)
	return hosts
}

func shellQuoteCaps(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func firstNonEmptyCaps(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func truncateCaps(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func maskCaps(s string) string {
	if !strings.Contains(s, "@") {
		return s
	}
	parts := strings.SplitN(s, "@", 2)
	if len(parts[0]) <= 1 {
		return "*@" + parts[1]
	}
	return parts[0][:1] + "***@" + parts[1]
}
