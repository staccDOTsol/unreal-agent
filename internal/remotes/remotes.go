// Package remotes discovers SSH-reachable machines and uses their screens,
// microphones, GPUs and local model servers.
package remotes

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/internal/settings"
)

// Device is a probed SSH machine.
type Device struct {
	Name       string   `json:"name"`
	Target     string   `json:"target"`
	Online     bool     `json:"online"`
	OS         string   `json:"os,omitempty"`
	CPU        string   `json:"cpu,omitempty"`
	GPU        string   `json:"gpu,omitempty"`
	Screen     bool     `json:"screen"`
	ScreenW    int      `json:"screen_width,omitempty"`
	ScreenH    int      `json:"screen_height,omitempty"`
	Mic        bool     `json:"mic"`
	MicTool    string   `json:"mic_tool,omitempty"`
	Whisper    bool     `json:"whisper"`
	OllamaPort int      `json:"ollama_port,omitempty"`
	LlamaPort  int      `json:"llama_port,omitempty"`
	VLLMPort   int      `json:"vllm_port,omitempty"`
	ModelPort  int      `json:"model_port,omitempty"`
	Models     []string `json:"models,omitempty"`
	Error      string   `json:"error,omitempty"`
}

// Candidate is a possible SSH target.
type Candidate struct {
	Name   string
	Target string
}

const sshBase = "ssh -o BatchMode=yes -o ConnectTimeout=4 -o StrictHostKeyChecking=accept-new"

func sshArgs(target, command string) []string {
	return []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=4",
		"-o", "StrictHostKeyChecking=accept-new",
		target, command,
	}
}

// Candidates merges configured remotes with Host aliases from ~/.ssh/config.
func Candidates(home string, cfg settings.Settings) []Candidate {
	seen := map[string]bool{}
	var out []Candidate
	add := func(name, target string) {
		name = strings.TrimSpace(name)
		if name == "" || strings.ContainsAny(name, "*?!") || seen[name] {
			return
		}
		seen[name] = true
		if target == "" {
			target = name
		}
		out = append(out, Candidate{Name: name, Target: target})
	}
	for _, remote := range cfg.Remotes {
		name := remote.Name
		if name == "" {
			name = remote.Host
		}
		add(name, remote.Target())
	}
	if home != "" {
		data, err := os.ReadFile(filepath.Join(home, ".ssh", "config"))
		if err == nil {
			scanner := bufio.NewScanner(bytes.NewReader(data))
			for scanner.Scan() {
				line := strings.TrimSpace(scanner.Text())
				lower := strings.ToLower(line)
				if !strings.HasPrefix(lower, "host ") && !strings.HasPrefix(lower, "host\t") {
					continue
				}
				fields := strings.Fields(line)
				for _, field := range fields[1:] {
					if strings.ContainsAny(field, "*?!") {
						continue
					}
					add(field, field)
				}
			}
		}
	}
	return out
}

const probeScript = `sh -c '
s=$(uname -s 2>/dev/null || echo unknown); echo "os=$s"
if [ "$s" = Darwin ]; then
  echo "cpu=$(sysctl -n machdep.cpu.brand_string 2>/dev/null)"
  system_profiler SPDisplaysDataType 2>/dev/null | awk -F": " "/Chipset Model:/{print \"gpu=\" \$2; exit}"
  system_profiler SPDisplaysDataType 2>/dev/null | awk "/Resolution:/{print \"display=\" \$2; exit}"
  command -v screencapture >/dev/null 2>&1 && echo "screen=1"
  command -v ffmpeg >/dev/null 2>&1 && echo "mic=ffmpeg"
else
  if command -v nvidia-smi >/dev/null 2>&1; then
    g=$(nvidia-smi --query-gpu=name,memory.total --format=csv,noheader 2>/dev/null | head -1)
    [ -n "$g" ] && echo "gpu=$g"
  fi
  command -v arecord >/dev/null 2>&1 && echo "mic=arecord"
  command -v parecord >/dev/null 2>&1 && echo "mic=parecord"
  command -v ffmpeg >/dev/null 2>&1 && echo "ffmpeg=1"
  [ -n "$DISPLAY" ] && command -v ffmpeg >/dev/null 2>&1 && echo "screen=1"
fi
command -v whisper-cli >/dev/null 2>&1 && echo "whisper=1"
for p in 11434 8080 8000; do
  if command -v curl >/dev/null 2>&1; then
    curl -s --max-time 1 -o /dev/null "http://127.0.0.1:$p/v1/models" 2>/dev/null && echo "model_openai=$p"
    curl -s --max-time 1 -o /dev/null "http://127.0.0.1:$p/api/tags" 2>/dev/null && echo "model_ollama=$p"
  fi
done
echo "done=1"
'`

// Probe runs one SSH probe command and returns capabilities.
func Probe(ctx context.Context, candidate Candidate) Device {
	device := Device{Name: candidate.Name, Target: candidate.Target}
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "ssh", sshArgs(candidate.Target, probeScript)...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		device.Error = strings.TrimSpace(errBuf.String())
		if device.Error == "" {
			device.Error = err.Error()
		}
		device.Error = strings.Split(device.Error, "\n")[0]
		return device
	}
	device.Online = true
	resolution := regexp.MustCompile(`(\d+)\s*x\s*(\d+)`)
	for _, line := range strings.Split(out.String(), "\n") {
		line = strings.TrimSpace(line)
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch key {
		case "os":
			device.OS = value
		case "cpu":
			device.CPU = value
		case "gpu":
			device.GPU = strings.TrimSpace(value)
		case "screen":
			device.Screen = value == "1" || value != ""
		case "display":
			if m := resolution.FindStringSubmatch(value); len(m) == 3 {
				device.ScreenW, _ = strconv.Atoi(m[1])
				device.ScreenH, _ = strconv.Atoi(m[2])
			}
		case "mic", "ffmpeg":
			if key == "mic" || !device.Mic {
				device.Mic = true
				device.MicTool = value
				if key == "ffmpeg" && device.MicTool == "" {
					device.MicTool = "ffmpeg"
				}
			}
		case "whisper":
			device.Whisper = value == "1"
		case "model_openai":
			port, _ := strconv.Atoi(value)
			if port == 8080 || port == 8000 {
				if port == 8080 {
					device.LlamaPort = port
				} else {
					device.VLLMPort = port
				}
				if device.ModelPort == 0 {
					device.ModelPort = port
				}
			}
		case "model_ollama":
			port, _ := strconv.Atoi(value)
			if port == 11434 {
				device.OllamaPort = port
				if device.ModelPort == 0 {
					device.ModelPort = port
				}
			}
		}
	}
	// If a local model server is reachable, ask it for model names.
	if device.ModelPort != 0 {
		device.Models = ListModels(ctx, candidate.Target, device.ModelPort)
	}
	return device
}

// ListModels queries a remote OpenAI/Ollama-compatible local model server over SSH.
func ListModels(ctx context.Context, target string, port int) []string {
	if port == 0 {
		return nil
	}
	script := fmt.Sprintf(`sh -c 'curl -s --max-time 2 http://127.0.0.1:%d/v1/models || curl -s --max-time 2 http://127.0.0.1:%d/api/tags'`, port, port)
	cctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "ssh", sshArgs(target, script)...)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if json.Unmarshal(out, &parsed) != nil {
		return nil
	}
	var names []string
	for _, m := range parsed.Data {
		if strings.TrimSpace(m.ID) != "" {
			names = append(names, m.ID)
		}
	}
	if len(names) == 0 {
		for _, m := range parsed.Models {
			if strings.TrimSpace(m.Name) != "" {
				names = append(names, m.Name)
			}
		}
	}
	return names
}

// CaptureScreen fetches one PNG screenshot from the remote machine.
func CaptureScreen(ctx context.Context, target string) ([]byte, error) {
	script := `sh -c 'if command -v screencapture >/dev/null 2>&1; then screencapture -x -t png -; elif command -v ffmpeg >/dev/null 2>&1; then ffmpeg -loglevel error -f x11grab -video_size 1920x1080 -i :0.0 -frames:v 1 -f image2pipe -vcodec png -; else echo "no remote screen capture tool" >&2; exit 1; fi'`
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "ssh", sshArgs(target, script)...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("remote screen %s: %v: %s", target, err, strings.TrimSpace(errBuf.String()))
	}
	if out.Len() == 0 {
		return nil, errors.New("remote screen returned no png")
	}
	return out.Bytes(), nil
}

// CaptureAudio records a WAV clip from the remote microphone.
func CaptureAudio(ctx context.Context, target string, seconds int) ([]byte, error) {
	if seconds <= 0 {
		seconds = 5
	}
	script := fmt.Sprintf(`sh -c 'if command -v ffmpeg >/dev/null 2>&1; then ffmpeg -loglevel error -f avfoundation -i ":0" -t %d -f wav -ar 16000 -ac 1 - ; elif command -v arecord >/dev/null 2>&1; then arecord -q -f S16_LE -r 16000 -c 1 -d %d -t wav - ; elif command -v parecord >/dev/null 2>&1; then parecord --format=s16le --rate=16000 --channels=1 --file-format=wav - ; else echo "no remote mic recorder" >&2; exit 1; fi'`, seconds, seconds)
	cctx, cancel := context.WithTimeout(ctx, time.Duration(seconds+15)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "ssh", sshArgs(target, script)...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("remote mic %s: %v: %s", target, err, strings.TrimSpace(errBuf.String()))
	}
	return out.Bytes(), nil
}

// TunnelSpec describes a local SSH port forward to a remote model server.
type TunnelSpec struct {
	Name       string
	Target     string
	LocalPort  int
	RemotePort int
}

// DefaultLocalPort picks a stable local port for a remote model port.
func DefaultLocalPort(remotePort int) int {
	switch remotePort {
	case 11434:
		return 18434
	case 8080:
		return 18080
	case 8000:
		return 18000
	default:
		return 20000 + remotePort
	}
}

// StartTunnel spawns a detached ssh -L tunnel and waits until it accepts connections.
func StartTunnel(ctx context.Context, spec TunnelSpec) (int, error) {
	if spec.LocalPort == 0 {
		spec.LocalPort = DefaultLocalPort(spec.RemotePort)
	}
	if spec.RemotePort == 0 {
		return 0, errors.New("remote model port is zero")
	}
	if LocalPortOpen(spec.LocalPort) {
		return 0, nil
	}
	cmd := exec.Command("ssh", "-N",
		"-o", "BatchMode=yes",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ServerAliveInterval=30",
		"-o", "StrictHostKeyChecking=accept-new",
		"-L", fmt.Sprintf("127.0.0.1:%d:127.0.0.1:%d", spec.LocalPort, spec.RemotePort),
		spec.Target)
	if err := startDetached(cmd); err != nil {
		return 0, err
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", spec.LocalPort), 300*time.Millisecond)
		if err == nil {
			conn.Close()
			return cmd.Process.Pid, nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	return 0, fmt.Errorf("ssh tunnel to %s:%d did not open on localhost:%d", spec.Target, spec.RemotePort, spec.LocalPort)
}

// EnsureTunnel starts a tunnel for a configured remote/local model port pair.
func EnsureTunnel(ctx context.Context, cfg settings.RemoteConfig) (int, error) {
	if cfg.ModelPort == 0 {
		return 0, errors.New("no remote model port configured")
	}
	local := cfg.LocalPort
	if local == 0 {
		local = DefaultLocalPort(cfg.ModelPort)
	}
	return StartTunnel(ctx, TunnelSpec{Name: cfg.Name, Target: cfg.Target(), LocalPort: local, RemotePort: cfg.ModelPort})
}

// LocalPortOpen reports whether a local TCP listener is accepting connections.
func LocalPortOpen(port int) bool {
	if port <= 0 {
		return false
	}
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 250*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}
