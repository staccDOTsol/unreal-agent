// Package preflight runs the quick startup "sus": SSH reachability (local +
// wider LAN), per-CLI inference smoke tests and model coverage. Results are
// cached in ~/.unreal-agent/preflight.json and refreshed asynchronously so
// startup never blocks.
package preflight

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/unreallabsai/unreal-agent/internal/settings"
)

type CLIStatus struct {
	Name      string   `json:"name"`
	Path      string   `json:"path,omitempty"`
	Installed bool     `json:"installed"`
	Configs   []string `json:"configs,omitempty"`
	SmokeOK   bool     `json:"smoke_ok"`
	Status    string   `json:"status,omitempty"` // ok | quota | unpaid | error | missing | no-smoke
	Model     string   `json:"model,omitempty"`
	Millis    int64    `json:"millis,omitempty"`
	Output    string   `json:"output,omitempty"`
	Error     string   `json:"error,omitempty"`
	Note      string   `json:"note,omitempty"`
	SmokeAt   int64    `json:"smoke_at,omitempty"`
}

type SSHMachine struct {
	Name   string   `json:"name"`
	Target string   `json:"target"`
	Online bool     `json:"online"`
	OS     string   `json:"os,omitempty"`
	Arch   string   `json:"arch,omitempty"`
	MemGB  float64  `json:"mem_gb,omitempty"`
	CPU    string   `json:"cpu,omitempty"`
	CLIs   []string `json:"clis,omitempty"`
	Err    string   `json:"err,omitempty"`
	Millis int64    `json:"millis,omitempty"`
}

type ModelServer struct {
	URL    string   `json:"url"`
	OK     bool     `json:"ok"`
	Models []string `json:"models,omitempty"`
	Err    string   `json:"err,omitempty"`
}

type Report struct {
	At            string          `json:"at"`
	ElapsedMs     int64           `json:"elapsed_ms"`
	Local         map[string]any  `json:"local"`
	SSH           []SSHMachine    `json:"ssh"`
	CLIs          []CLIStatus     `json:"clis"`
	ModelServers  []ModelServer   `json:"model_servers"`
	ModelCoverage []string        `json:"model_coverage"`
	InferenceMode string          `json:"inference_mode"`
	ScreenCtrl    map[string]bool `json:"screencontroller"`
	Final         bool            `json:"final"`
}

var (
	mu      sync.Mutex
	running bool

	cachedPath = func(home string) string { return filepath.Join(home, ".unreal-agent", "preflight.json") }
)

// Cached returns the last report (fast, never blocks).
func Cached(home string) *Report {
	data, err := os.ReadFile(cachedPath(home))
	if err != nil {
		return nil
	}
	var r Report
	if json.Unmarshal(data, &r) != nil {
		return nil
	}
	return &r
}

// RefreshAsync kicks off a background preflight if one isn't already running.
// Phase 1 (quick: SSH + model servers + CLI detection) is written to cache as
// soon as it is ready; phase 2 (CLI smoke tests) runs afterwards in parallel.
func RefreshAsync(home string, force ...bool) {
	mu.Lock()
	if running {
		mu.Unlock()
		return
	}
	running = true
	mu.Unlock()
	f := len(force) > 0 && force[0]
	go func() {
		defer func() { mu.Lock(); running = false; mu.Unlock() }()
		prev := Cached(home)
		quick := Quick(home)
		writeReport(home, quick)
		full := RunWithOptions(home, f)
		writeReport(home, full)
		_ = prev
	}()
}

func writeReport(home string, r *Report) {
	if r == nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(cachedPath(home)), 0o755)
	if data, err := json.MarshalIndent(r, "", "  "); err == nil {
		_ = os.WriteFile(cachedPath(home), data, 0o644)
	}
}

// Quick does the fast, non-blocking-kosher phase only: local info, SSH probe,
// model-server HTTP probes, screencontroller probe and CLI presence detection
// (no smoke prompts). Bound by ~7s worst case, all probes in parallel.
func Quick(home string) *Report {
	started := time.Now()
	r := &Report{At: started.Format(time.RFC3339), Local: map[string]any{}, Final: false}
	host, _ := os.Hostname()
	r.Local["hostname"] = host
	r.Local["os"] = runtime.GOOS
	r.Local["arch"] = runtime.GOARCH
	r.Local["cpu"] = localCPU()
	r.Local["mem_gb"] = localMemGB()
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); r.SSH = susSSH(home) }()
	go func() { defer wg.Done(); r.ModelServers = susModelServers() }()
	go func() { defer wg.Done(); r.CLIs = susCLIsDetect(home) }()
	wg.Wait()
	r.ScreenCtrl = map[string]bool{}
	var swg sync.WaitGroup
	var smu sync.Mutex
	for _, m := range r.SSH {
		if m.Online && (m.OS == "Darwin" || strings.HasPrefix(m.Name, "mac")) {
			m := m
			swg.Add(1)
			go func() {
				defer swg.Done()
				ok := probeScreenController(m.Target)
				smu.Lock()
				r.ScreenCtrl[m.Name] = ok
				smu.Unlock()
			}()
		}
	}
	swg.Wait()
	r.ModelCoverage = quickCoverage(r)
	cfg, _ := settings.Load(home)
	r.InferenceMode = cfg.InferenceMode
	r.ElapsedMs = time.Since(started).Milliseconds()
	return r
}

func quickCoverage(r *Report) []string {
	cov := []string{}
	for _, c := range r.CLIs {
		if c.Installed && c.Status != "" && c.Status != "missing" && c.Status != "present" {
			cov = append(cov, c.Name)
		}
	}
	for _, ms := range r.ModelServers {
		if ms.OK {
			for _, m := range ms.Models {
				cov = append(cov, "llama:"+shortModel(m)+"@"+ms.URL)
			}
		}
	}
	return cov
}

// Run executes the full preflight synchronously (memoized smoke tests).
func Run(home string) *Report { return RunWithOptions(home, false) }

// RunWithOptions executes the preflight; force re-runs CLI smoke tests.
func RunWithOptions(home string, force bool) *Report {
	started := time.Now()
	prev := Cached(home)
	r := Quick(home)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); r.CLIs = susCLIs(home, prev, force) }()
	wg.Wait()
	cov := []string{}
	for _, c := range r.CLIs {
		if c.SmokeOK {
			cov = append(cov, c.Name+modelSuffix(c))
		}
	}
	for _, ms := range r.ModelServers {
		if ms.OK {
			for _, m := range ms.Models {
				cov = append(cov, "llama:"+shortModel(m)+"@"+ms.URL)
			}
		}
	}
	r.ModelCoverage = cov
	cfg, _ := settings.Load(home)
	r.InferenceMode = cfg.InferenceMode
	r.Final = true
	r.ElapsedMs = time.Since(started).Milliseconds()
	return r
}

func modelSuffix(c CLIStatus) string {
	if c.Model != "" {
		return "[" + c.Model + "]"
	}
	return ""
}

func shortModel(m string) string {
	if i := strings.LastIndexAny(m, "/\\"); i >= 0 {
		return m[i+1:]
	}
	return m
}

func localCPU() string {
	out, _ := exec.Command("sysctl", "-n", "machdep.cpu.brand_string").Output()
	if strings.TrimSpace(string(out)) != "" {
		return strings.TrimSpace(string(out))
	}
	out, _ = exec.Command("uname", "-m").Output()
	return strings.TrimSpace(string(out))
}

func localMemGB() float64 {
	out, _ := exec.Command("sysctl", "-n", "hw.memsize").Output()
	var n int64
	for _, ch := range strings.TrimSpace(string(out)) {
		if ch < '0' || ch > '9' {
			return 0
		}
		n = n*10 + int64(ch-'0')
	}
	if n == 0 {
		return 0
	}
	return float64(n) / (1 << 30)
}

func runCtx(ctx context.Context, timeout time.Duration, name string, args ...string) (string, error) {
	c, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(c, name, args...)
	cmd.Env = append(os.Environ(), "TERM=dumb")
	out, err := cmd.CombinedOutput()
	return string(out), err
}
