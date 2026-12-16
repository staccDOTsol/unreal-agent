package preflight

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/unreallabsai/unreal-agent/internal/remotes"
	"github.com/unreallabsai/unreal-agent/internal/settings"
)

var ansiRE = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func cleanOutput(s string) string {
	s = ansiRE.ReplaceAllString(s, "")
	s = strings.TrimSpace(strings.Join(strings.Fields(s), " "))
	if len(s) > 160 {
		s = s[:160]
	}
	return s
}

const sshProbeUnix = `sh -c 'echo "os=$(uname -s 2>/dev/null)"; echo "arch=$(uname -m 2>/dev/null)"; echo "mem=$(sysctl -n hw.memsize 2>/dev/null /*)"; echo "cpu=$(sysctl -n machdep.cpu.brand_string 2>/dev/null)"; for c in claude codex pi opencode ollama llama-server; do for d in "$HOME/.local/bin" /opt/homebrew/bin /usr/local/bin "$HOME/.bun/bin" "$HOME/.pi/agent/bin"; do [ -x "$d/$c" ] && echo "cli=$c"; done; command -v "$c" >/dev/null 2>&1 && echo "cli=$c"; done'`

const sshProbeWindows = `powershell -NoProfile -Command "$m=(Get-CimInstance Win32_ComputerSystem).TotalPhysicalMemory; Write-Output ('os=Windows'); Write-Output ('mem='+$m); Write-Output ('cpu='+((Get-CimInstance Win32_Processor).Name)); foreach($c in 'claude','codex','pi','opencode','ollama','llama-server'){ if(Get-Command $c -ErrorAction SilentlyContinue){ Write-Output ('cli='+$c) } }"`

func sshResolvedHost(alias string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ssh", "-G", alias).Output()
	if err != nil {
		return alias
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(strings.ToLower(line), "hostname ") {
			return strings.TrimSpace(line[len("hostname "):])
		}
	}
	return alias
}

func susSSH(home string) []SSHMachine {
	cfg, _ := settings.Load(home)
	raw := remotes.Candidates(home, cfg)
	// dedupe aliases that resolve to the same machine (e.g. win1 == amd);
	// deterministic alphabetical order keeps the canonical alias first.
	sort.Slice(raw, func(i, j int) bool { return raw[i].Name < raw[j].Name })
	seenHost := map[string]bool{}
	cands := make([]remotes.Candidate, 0, len(raw))
	for _, c := range raw {
		h := strings.ToLower(sshResolvedHost(c.Name))
		if seenHost[h] {
			continue
		}
		seenHost[h] = true
		cands = append(cands, c)
	}
	var mu sync.Mutex
	out := make([]SSHMachine, 0, len(cands))
	var wg sync.WaitGroup
	for _, cand := range cands {
		cand := cand
		wg.Add(1)
		go func() {
			defer wg.Done()
			m := SSHMachine{Name: cand.Name, Target: cand.Target}
			started := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
			defer cancel()
			body, err := sshRun(ctx, cand.Target, sshProbeUnix, 6*time.Second)
			if !strings.Contains(body, "os=") {
				// Windows host: retry with PowerShell probe
				if b2, _ := sshRun(ctx, cand.Target, sshProbeWindows, 6*time.Second); strings.Contains(b2, "os=") {
					body = b2
					err = nil
				}
			}
			m.Millis = time.Since(started).Milliseconds()
			if !strings.Contains(body, "os=") {
				if err != nil {
					m.Err = cleanOutput(err.Error())
				} else {
					m.Err = "probe failed"
				}
				mu.Lock()
				out = append(out, m)
				mu.Unlock()
				return
			}
			err = nil
			m.Online = true
			seenCLI := map[string]bool{}
			for _, line := range strings.Split(body, "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "os=") {
					m.OS = strings.TrimPrefix(line, "os=")
				} else if strings.HasPrefix(line, "arch=") {
					m.Arch = strings.TrimPrefix(line, "arch=")
				} else if strings.HasPrefix(line, "mem=") {
					if n, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(line, "mem=")), 64); err == nil && n > 0 {
						m.MemGB = n / (1 << 30)
					}
				} else if strings.HasPrefix(line, "cpu=") {
					m.CPU = strings.TrimPrefix(line, "cpu=")
				} else if strings.HasPrefix(line, "cli=") {
					c := strings.TrimPrefix(line, "cli=")
					if !seenCLI[c] {
						seenCLI[c] = true
						m.CLIs = append(m.CLIs, c)
					}
				}
			}
			sort.Strings(m.CLIs)
			mu.Lock()
			out = append(out, m)
			mu.Unlock()
		}()
	}
	wg.Wait()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func sshRun(ctx context.Context, target, script string, timeout time.Duration) (string, error) {
	c, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	bash := "ssh"
	args := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=4", "-o", "StrictHostKeyChecking=accept-new", target, script}
	cmd := newCmd(c, bash, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

type cliSpec struct {
	name     string
	args     []string
	configs  []string // relative to home; dirs or files
	modelCmd string   // optional command to discover configured model
}

var cliSpecs = []cliSpec{
	{"pi", []string{"-p", "Reply with exactly: OK"}, []string{".pi/agent/settings.json", ".pi/agent/auth.json", ".pi/agent/models.json"}, ""},
	{"opencode", []string{"run", "Reply with exactly: OK"}, []string{".local/share/opencode/auth.json", ".config/opencode/opencode.json"}, ""},
	{"hermes", []string{"-z", "Reply with exactly: OK"}, []string{".hermes", ".config/hermes"}, ""},
	{"claude", []string{"-p", "Reply with exactly: OK"}, []string{".claude.json", ".claude/.credentials.json"}, ""},
	{"claude-ablit", []string{"-p", "Reply with exactly: OK"}, []string{".claude.json", ".claude/.credentials.json"}, ""},
	{"codex", []string{"exec", "--skip-git-repo-check", "Reply with exactly: OK"}, []string{".codex/auth.json", ".codex/config.toml"}, ""},
	{"goose", []string{"run", "-t", "Reply with exactly: OK"}, []string{".config/goose"}, ""},
}

// cliExtra are detected (presence/configs) without a smoke prompt.
var cliExtra = []string{"grok", "gemini", "qwen", "cursor-agent", "copilot", "aider", "llm", "mods", "sgpt", "aichat", "buzz", "omp", "deepseek-flash-4-1", "deepseek-v4-pro", "llama-cli", "llama-server", "ollama"}

const smokeTTLSeconds = 600

func susCLIs(home string, prev *Report, force bool) []CLIStatus {
	prevByName := map[string]CLIStatus{}
	if prev != nil && !force {
		for _, c := range prev.CLIs {
			prevByName[c.Name] = c
		}
	}
	out := make([]CLIStatus, 0, len(cliSpecs))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, spec := range cliSpecs {
		spec := spec
		wg.Add(1)
		go func() {
			defer wg.Done()
			st := CLIStatus{Name: spec.name}
			path, err := lookPath(spec.name)
			if err != nil {
				st.Status = "missing"
				mu.Lock()
				out = append(out, st)
				mu.Unlock()
				return
			}
			st.Installed = true
			st.Path = path
			for _, rel := range spec.configs {
				p := filepath.Join(home, rel)
				if _, err := os.Stat(p); err == nil {
					st.Configs = append(st.Configs, rel)
				}
			}
			// memoized smoke result: skip re-running expensive CLIs within TTL
			if old, ok := prevByName[spec.name]; ok && old.SmokeAt > 0 && time.Now().Unix()-old.SmokeAt < smokeTTLSeconds && old.Path == path {
				old.Configs = st.Configs
				mu.Lock()
				out = append(out, old)
				mu.Unlock()
				return
			}
			limit := 9 * time.Second
			switch spec.name {
			case "codex":
				limit = 4 * time.Second
			case "goose":
				limit = 3 * time.Second
			case "hermes":
				limit = 5 * time.Second
			}
			started := time.Now()
			c, cancel := context.WithTimeout(context.Background(), limit)
			defer cancel()
			cmd := newCmd(c, path, spec.args...)
			cmd.Env = append(os.Environ(), "TERM=dumb", "NO_COLOR=1")
			raw, rerr := cmd.CombinedOutput()
			st.Millis = time.Since(started).Milliseconds()
			st.SmokeAt = time.Now().Unix()
			text := cleanOutput(string(raw))
			st.Output = text
			lower := strings.ToLower(text)
			ok := rerr == nil && strings.Contains(text, "OK") && !strings.Contains(lower, "limit") && !strings.Contains(lower, "unpaid") && !strings.Contains(lower, "reconnecting") && !strings.Contains(lower, "error") && !strings.Contains(lower, "billing") && !strings.Contains(lower, "credits") && !strings.Contains(lower, "usage")
			st.SmokeOK = ok
			switch {
			case ok:
				st.Status = "ok"
			case strings.Contains(lower, "unpaid") || strings.Contains(lower, "billing") || strings.Contains(lower, "payment"):
				st.Status = "unpaid"
			case strings.Contains(lower, "limit") || strings.Contains(lower, "usage") || strings.Contains(lower, "quota") || strings.Contains(lower, "credits"):
				st.Status = "quota"
			default:
				st.Status = "error"
			}
			if ok {
				if i := strings.Index(text, "·"); i >= 0 && i+1 < len(text) {
					st.Model = strings.TrimSpace(text[i+len("·"):])
					if j := strings.IndexAny(st.Model, " "); j > 0 {
						st.Model = st.Model[:j]
					}
				}
			} else if rerr != nil {
				st.Error = cleanOutput(rerr.Error())
			}
			mu.Lock()
			out = append(out, st)
			mu.Unlock()
		}()
	}
	wg.Wait()
	for _, name := range cliExtra {
		st := CLIStatus{Name: name, Status: "missing"}
		if path, err := lookPath(name); err == nil {
			st.Installed, st.Path, st.Status = true, path, "present"
			st.Note = "detected (no smoke test)"
		}
		mu.Lock()
		out = append(out, st)
		mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func susModelServers() []ModelServer {
	targets := []struct{ url, path string }{
		{"http://127.0.0.1:8088", "/v1/models"},
		{"http://127.0.0.1:8877", "/v1/models"},
		{"http://127.0.0.1:8484", "/v1/models"},
		{"http://127.0.0.1:11434", "/api/tags"},
	}
	out := make([]ModelServer, 0, len(targets))
	var mu sync.Mutex
	var wg sync.WaitGroup
	client := &http.Client{Timeout: 900 * time.Millisecond}
	for _, t := range targets {
		t := t
		wg.Add(1)
		go func() {
			defer wg.Done()
			ms := ModelServer{URL: t.url}
			resp, err := client.Get(t.url + t.path)
			if err != nil {
				ms.Err = cleanOutput(err.Error())
				mu.Lock()
				out = append(out, ms)
				mu.Unlock()
				return
			}
			defer resp.Body.Close()
			var data struct {
				Data []struct {
					ID string `json:"id"`
				} `json:"data"`
				Models []struct {
					Name  string `json:"name"`
					Model string `json:"model"`
				} `json:"models"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&data)
			ms.OK = resp.StatusCode >= 200 && resp.StatusCode < 300
			for _, d := range data.Data {
				if d.ID != "" {
					ms.Models = append(ms.Models, d.ID)
				}
			}
			for _, m := range data.Models {
				if m.Model != "" {
					ms.Models = append(ms.Models, m.Model)
				} else if m.Name != "" {
					ms.Models = append(ms.Models, m.Name)
				}
			}
			mu.Lock()
			out = append(out, ms)
			mu.Unlock()
		}()
	}
	wg.Wait()
	sort.Slice(out, func(i, j int) bool { return out[i].URL < out[j].URL })
	return out
}

func probeScreenController(target string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	body, err := sshRun(ctx, target, `curl -s -m 2 http://127.0.0.1:8790/health || curl -s -m 2 http://127.0.0.1:8790/`, 4*time.Second)
	return err == nil && (strings.Contains(body, `"ok":true`) || strings.Contains(body, "screencontroller"))
}

// String renders a compact human summary.
func (r *Report) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "preflight %s (%dms) mode=%s\n", r.At, r.ElapsedMs, r.InferenceMode)
	fmt.Fprintf(&b, "local: %v %v %v GB %v\n", r.Local["hostname"], r.Local["os"], r.Local["mem_gb"], r.Local["cpu"])
	for _, m := range r.SSH {
		if m.Online {
			fmt.Fprintf(&b, "ssh %-5s online %-7s %.0fGB clis=%v sc=%v\n", m.Name, m.OS, m.MemGB, m.CLIs, r.ScreenCtrl[m.Name])
		} else {
			fmt.Fprintf(&b, "ssh %-5s OFF %s\n", m.Name, m.Err)
		}
	}
	for _, c := range r.CLIs {
		state := c.Status
		if state == "" {
			if c.Installed && c.SmokeOK {
				state = "OK"
			} else if c.Installed {
				state = "FAIL"
			} else {
				state = "missing"
			}
		}
		if c.SmokeOK {
			state = "OK"
		}
		fmt.Fprintf(&b, "cli %-9s %-7s %s %s\n", c.Name, state, c.Model, c.Output)
	}
	for _, s := range r.ModelServers {
		if s.OK {
			fmt.Fprintf(&b, "model %-22s %v\n", s.URL, s.Models)
		} else {
			fmt.Fprintf(&b, "model %-22s down\n", s.URL)
		}
	}
	fmt.Fprintf(&b, "coverage: %v\n", r.ModelCoverage)
	return b.String()
}

func lookPath(name string) (string, error) {
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	home, _ := os.UserHomeDir()
	for _, dir := range []string{filepath.Join(home, ".local", "bin"), filepath.Join(home, "bin"), filepath.Join(home, ".bun", "bin"), filepath.Join(home, ".pi", "agent", "bin"), filepath.Join(home, ".opencode", "bin")} {
		p := filepath.Join(dir, name)
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p, nil
		}
	}
	return "", exec.ErrNotFound
}

// susCLIsDetect does presence + config detection only (no smoke prompts).
func susCLIsDetect(home string) []CLIStatus {
	cache := map[string]CLIStatus{}
	if prev := Cached(home); prev != nil {
		for _, c := range prev.CLIs {
			cache[c.Name] = c
		}
	}
	out := []CLIStatus{}
	for _, spec := range cliSpecs {
		st := CLIStatus{Name: spec.name, Status: "missing"}
		if path, err := lookPath(spec.name); err == nil {
			st.Installed, st.Path = true, path
			st.Status = "present"
			for _, rel := range spec.configs {
				if _, err := os.Stat(filepath.Join(home, rel)); err == nil {
					st.Configs = append(st.Configs, rel)
				}
			}
			if old, ok := cache[spec.name]; ok && old.SmokeAt > 0 && time.Now().Unix()-old.SmokeAt < smokeTTLSeconds && old.Path == path {
				old.Configs = st.Configs
				st = old
			}
		}
		out = append(out, st)
	}
	for _, name := range cliExtra {
		st := CLIStatus{Name: name, Status: "missing"}
		if path, err := lookPath(name); err == nil {
			st.Installed, st.Path, st.Status = true, path, "present"
			st.Note = "detected (no smoke test)"
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
