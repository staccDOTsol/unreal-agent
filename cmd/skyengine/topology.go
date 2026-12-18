package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/unreallabsai/unreal-agent/internal/remotes"
)

// TopoNode is one SSH-reachable machine discovered at engine launch.
type TopoNode struct {
	Alias     string `json:"alias"`
	Hostname  string `json:"hostname,omitempty"`
	OS        string `json:"os,omitempty"`
	Arch      string `json:"arch,omitempty"`
	Online    bool   `json:"online"`
	Audio     bool   `json:"audio_server"`
	RemoteInk bool   `json:"remote_ink"`
	Skydive   bool   `json:"skydive_engine"`
	Self      bool   `json:"self,omitempty"`
	Error     string `json:"error,omitempty"`
}

type TopoSnapshot struct {
	At      string     `json:"at"`
	Local   string     `json:"local_hostname"`
	Nodes   []TopoNode `json:"nodes"`
	Mirrors []string   `json:"mirror_hosts"`
	AudioFB string     `json:"audio_fallback,omitempty"`
}

var (
	topoMu             sync.RWMutex
	topoSnapshot       TopoSnapshot
	topoMirrors        []string
	topoUpdated        time.Time
	audioFallback      string
	audioFallbackAlias string
	tunnelMu           sync.Mutex
	tunnelCmd          *exec.Cmd
	tunnelTarget       string
)

const topoProbeScript = `h=$(hostname 2>/dev/null || uname -n); printf 'hn=%s\n' "$h"; printf 'os=%s\n' "$(uname -s 2>/dev/null)"; printf 'arch=%s\n' "$(uname -m 2>/dev/null)"; curl -sf -m 1 http://127.0.0.1:8180/health >/dev/null 2>&1 && echo audio=1 || echo audio=0; curl -sf -m 1 http://127.0.0.1:8791/health >/dev/null 2>&1 && echo ink=1 || echo ink=0; curl -sf -m 1 http://127.0.0.1:8599/status >/dev/null 2>&1 && echo sky=1 || echo sky=0`

func sshBaseArgs(home string) []string {
	args := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=5", "-o", "StrictHostKeyChecking=accept-new"}
	if cfg := filepath.Join(home, ".ssh", "config"); fileExists(cfg) {
		args = append(args, "-F", cfg)
	}
	if key := filepath.Join(home, ".ssh", "id_ed25519"); fileExists(key) {
		args = append(args, "-i", key)
	}
	return args
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func localHostShort() string {
	h, _ := os.Hostname()
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), ".local"))
}

func probeTopoNode(home string, cand remotes.Candidate, local string) TopoNode {
	node := TopoNode{Alias: cand.Name}
	target := cand.Target
	if strings.TrimSpace(target) == "" {
		target = cand.Name
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	args := append(sshBaseArgs(home), target, topoProbeScript)
	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Env = append(os.Environ(), "HOME="+home)
	out, err := cmd.Output()
	if err != nil {
		node.Error = err.Error()
		return node
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "hn="):
			node.Hostname = strings.TrimPrefix(line, "hn=")
		case strings.HasPrefix(line, "os="):
			node.OS = strings.TrimPrefix(line, "os=")
		case strings.HasPrefix(line, "arch="):
			node.Arch = strings.TrimPrefix(line, "arch=")
		case line == "audio=1":
			node.Audio = true
		case line == "ink=1":
			node.RemoteInk = true
		case line == "sky=1":
			node.Skydive = true
		}
	}
	if node.Hostname == "" {
		node.Error = "empty probe"
		return node
	}
	node.Online = true
	hnShort := strings.ToLower(strings.TrimSuffix(node.Hostname, ".local"))
	if local != "" && hnShort == local {
		node.Self = true
	}
	return node
}

func setAudioFallback(base string) {
	topoMu.Lock()
	audioFallback = strings.TrimRight(strings.TrimSpace(base), "/")
	topoMu.Unlock()
}

func getAudioFallback() string {
	topoMu.RLock()
	defer topoMu.RUnlock()
	return audioFallback
}

func currentMirrorHosts() []string {
	topoMu.RLock()
	hosts := append([]string(nil), topoMirrors...)
	topoMu.RUnlock()
	if len(hosts) > 0 {
		return hosts
	}
	return skyCfg.Screencontroller.Hosts
}

func sshTunnelArgs(home, alias, localPort, remotePort string) []string {
	args := []string{"-N", "-o", "BatchMode=yes", "-o", "ExitOnForwardFailure=yes", "-o", "ServerAliveInterval=30", "-o", "ServerAliveCountMax=3", "-o", "StrictHostKeyChecking=accept-new"}
	if cfg := filepath.Join(home, ".ssh", "config"); fileExists(cfg) {
		args = append(args, "-F", cfg)
	}
	if key := filepath.Join(home, ".ssh", "id_ed25519"); fileExists(key) {
		args = append(args, "-i", key)
	}
	args = append(args, "-L", "127.0.0.1:"+localPort+":127.0.0.1:"+remotePort, alias)
	return args
}

// ensureAudioTunnel keeps a localhost SSH forward to a peer's MLX audio
// server (peer :8180 -> 127.0.0.1:8181). Restarts if the peer/alias changes.
func ensureAudioTunnel(home, alias string) bool {
	tunnelMu.Lock()
	defer tunnelMu.Unlock()
	if tunnelTarget == alias && tunnelCmd != nil && tunnelCmd.Process != nil {
		if httpOK("http://127.0.0.1:8181/health", 800*time.Millisecond) {
			return true
		}
		_ = tunnelCmd.Process.Kill()
	}
	tunnelTarget = alias
	cmd := exec.Command("ssh", sshTunnelArgs(home, alias, "8181", "8180")...)
	cmd.Env = append(os.Environ(), "HOME="+home)
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		logf(`{"topology_tunnel_error":%q,"alias":%q}`, err.Error(), alias)
		return false
	}
	tunnelCmd = cmd
	go func() { _ = cmd.Wait() }()
	for i := 0; i < 12; i++ {
		time.Sleep(200 * time.Millisecond)
		if httpOK("http://127.0.0.1:8181/health", 500*time.Millisecond) {
			logf(`{"topology_tunnel_up":%q,"local":"127.0.0.1:8181"}`, alias)
			return true
		}
	}
	return false
}

func httpOK(url string, timeout time.Duration) bool {
	c := &http.Client{Timeout: timeout}
	resp, err := c.Get(url)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// discoverTopology probes every SSH-reachable host from ~/.ssh/config plus
// configured remotes, writes ~/.unreal-agent/topology.json, and wires the
// engine to peer services (remote ink mirroring + peer MLX audio fallback).
func discoverTopology(home string) {
	local := localHostShort()
	cands := remotes.Candidates(home, skyCfg)
	nodes := make([]TopoNode, len(cands))
	var wg sync.WaitGroup
	for i, c := range cands {
		i, c := i, c
		wg.Add(1)
		go func() {
			defer wg.Done()
			nodes[i] = probeTopoNode(home, c, local)
		}()
	}
	wg.Wait()
	var mirrors []string
	var audioPeer string
	for _, n := range nodes {
		if !n.Online || n.Self {
			continue
		}
		if n.RemoteInk {
			mirrors = append(mirrors, n.Alias)
		}
		if n.Audio && audioPeer == "" {
			audioPeer = n.Alias
		}
	}
	snap := TopoSnapshot{
		At:      time.Now().Format(time.RFC3339),
		Local:   local,
		Nodes:   nodes,
		Mirrors: mirrors,
	}
	topoMu.RLock()
	prevMirrors := append([]string(nil), topoMirrors...)
	prevUpdated := topoUpdated
	topoMu.RUnlock()
	if len(prevMirrors) == 0 {
		// Survive an engine restart: reuse the previous topology snapshot's
		// mirrors if it is recent and this probe round missed a busy peer.
		topoPath := filepath.Join(home, ".unreal-agent", "topology.json")
		if data, rerr := os.ReadFile(topoPath); rerr == nil {
			var old TopoSnapshot
			if json.Unmarshal(data, &old) == nil && len(old.Mirrors) > 0 {
				if st, serr := os.Stat(topoPath); serr == nil && time.Since(st.ModTime()) < 10*time.Minute {
					prevMirrors = old.Mirrors
					prevUpdated = st.ModTime()
				}
			}
		}
	}
	// Sticky coordination: a single slow/timed-out probe under heavy peer load
	// must not drop known peers for coordination.
	if len(mirrors) == 0 && len(prevMirrors) > 0 && time.Since(prevUpdated) < 10*time.Minute {
		mirrors = prevMirrors
	}
	topoMu.Lock()
	topoSnapshot = snap
	topoMirrors = mirrors
	topoUpdated = time.Now()
	prevAlias := audioFallbackAlias
	topoMu.Unlock()
	if audioPeer != "" {
		if ensureAudioTunnel(home, audioPeer) {
			setAudioFallback("http://127.0.0.1:8181")
			topoMu.Lock()
			audioFallbackAlias = audioPeer
			topoMu.Unlock()
			snap.AudioFB = audioPeer
		}
	} else if prevAlias != "" && httpOK("http://127.0.0.1:8181/health", 800*time.Millisecond) {
		setAudioFallback("http://127.0.0.1:8181")
		snap.AudioFB = prevAlias
	}
	if data, err := json.MarshalIndent(snap, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(home, ".unreal-agent", "topology.json"), data, 0o644)
	}
	live, _ := json.Marshal(map[string]any{
		"topology_nodes": len(nodes),
		"mirrors":        mirrors,
		"audio_fallback": snap.AudioFB,
	})
	logf("%s", live)
}

func startTopologyDiscovery(home string) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logf(`{"topology_panic":%q}`, fmt.Sprint(r))
			}
		}()
		discoverTopology(home)
		// periodic re-discovery so newly online peers join/leave coordination
		t := time.NewTicker(60 * time.Second)
		defer t.Stop()
		for range t.C {
			discoverTopology(home)
		}
	}()
}
