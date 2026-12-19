// Command divebar is the local provider CLI + multi-lane computer-use control
// plane: pick a provider once, start the gateway and the screen-quadrant lanes,
// and let every screen (physical or virtual) run its own lanes concurrently.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/internal/cairncfg"
	"github.com/unreallabsai/unreal-agent/internal/gateway"
	"github.com/unreallabsai/unreal-agent/internal/lanes"
	"github.com/unreallabsai/unreal-agent/internal/preflight"
	"github.com/unreallabsai/unreal-agent/internal/providers"
	"github.com/unreallabsai/unreal-agent/internal/remotes"
	"github.com/unreallabsai/unreal-agent/internal/screencontroller"
	"github.com/unreallabsai/unreal-agent/internal/settings"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	home, _ := os.UserHomeDir()
	if value := strings.TrimSpace(os.Getenv("HOME")); value != "" {
		home = value
	}
	command := ""
	if len(args) > 0 {
		command = args[0]
		args = args[1:]
	}
	switch command {
	case "go", "gateway", "lanes", "swarm", "preflight", "sus", "remote", "devices", "screencontroller", "remoteink", "config", "providers", "topology", "cu":
		// startup: coalesce config + derive Cairn runtime files synchronously
		// (fast, ms); preflight refresh runs async in-process for daemons or as
		// a detached background process for short-lived commands.
		startupSync(home, command)
	}
	switch command {
	case "", "menu", "setup":
		return setupCommand(home, stdin, stdout, stderr)
	case "install":
		return installCommand(home, args, stdin, stdout, stderr)
	case "go":
		return goCommand(home, stdout, stderr)
	case "gateway":
		return gatewayCommand(home, args, stdout, stderr)
	case "lanes":
		return lanesCommand(home, args, stdout, stderr)
	case "do":
		return doCommand(home, strings.Join(args, " "), stdout, stderr)
	case "listen":
		return listenCommand(home, args, stdout, stderr)
	case "swarm":
		return swarmCommand(home, args, stdout, stderr)
	case "config":
		return configCommand(home, args, stdout, stderr)
	case "model":
		return modelCommand(home, args, stdout, stderr)
	case "providers":
		return providersCommand(home, stdout)
	case "remote", "devices":
		return remoteCommand(home, args, stdout, stderr)
	case "preflight", "sus":
		return preflightCommand(home, args, stdout, stderr)
	case "topology", "topo":
		return topologyCommand(home, args, stdout, stderr)
	case "capabilities", "caps", "agents", "agent-cli", "agent-clis":
		return capabilitiesCommand(home, args, stdin, stdout, stderr)
	case "remoteink":
		return remoteInkCommand(home, args, stdout, stderr)
	case "cu":
		return cuCommand(home, args, stdout, stderr)
	case "screencontroller":
		listen := "127.0.0.1:8790"
		for i := 0; i < len(args); i++ {
			if args[i] == "--listen" && i+1 < len(args) {
				listen = args[i+1]
			}
		}
		if err := screencontroller.Serve(listen); err != nil {
			fmt.Fprintf(stderr, "divebar: screencontroller: %v\n", err)
			return 1
		}
		return 0
	case "help", "-h", "--help":
		printHelp(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "divebar: unknown command %q\n\n", command)
		printHelp(stderr)
		return 2
	}
}

func printHelp(w io.Writer) {
	fmt.Fprint(w, `divebar — local provider CLI + multi-lane computer-use control plane

  divebar                 setup wizard (pick provider/key, model, topology)
  divebar install         install divebar into ~/.local/bin and configure
  divebar go              start gateway + lanes in the background
  divebar do <text>       one prompt -> coordinator plans -> lanes run async -> answer
  divebar listen [secs]   record the mic, transcribe locally, run the same swarm flow
  divebar swarm <goal>    run Cairn (fact/intent/hint search engine) with pi workers via the gateway
  divebar lanes           run the lane daemon in the foreground
  divebar gateway         run the OpenAI-compatible gateway in the foreground
  divebar providers       show detected providers, keys and CLIs
  divebar preflight       quick async startup sus: SSH hosts + CLI inference smoke + model coverage
  divebar topology        show window/display/quadrant/lane mapping + picking policy
  divebar cu obs|click|type|press|draw|...  agent-in-the-loop computer use via Skydive tools
  divebar screencontroller run the loopback screen-capture service (127.0.0.1:8790)
  divebar remoteink      run the mirrored-ink receiver + overlay (127.0.0.1:8791)
  divebar remote list     probe SSH machines for screens, mics, GPUs/local models
  divebar remote listen <host> [secs]
                          remote mic -> local whisper STT -> divebar swarm
  divebar remote model <host> [model]
                          SSH-tunnel a local model server on a remote GPU into the gateway
  divebar remote deploy [host...]
                          install + start screencontroller + remoteink on LAN SSH Macs
  divebar config          show config
  divebar config set <key> <value>
                          keys: provider model listen lanes_listen virtual_displays
                                quadrants system_prompt whisper_model inference_mode
                                cairn_port cairn_dir cairn_workers cairn_enabled
                                cairn_autostart skydive_enabled skydive_variant
                                skydive_admin skydive_cert skydive_key skydive_log
                                skydive_dc_log skydive_binary skydive_restart
                                screencontroller_port preflight_auto
  divebar model [id]      show or pin the model (/model works in chat too)
  divebar capabilities    index agentic CLIs, manage multi-sub plans/usage, route roles
  divebar agents          alias for capabilities
  divebar capabilities wips sync --both --cairn
                          reassign all current WIP subtasks across both Macs via Cairn blackboard

Topology: every screen (physical, remote or virtual) is split into quadrants
(default 4) and every quadrant is an independent async lane.
Virtual screens get frames pushed to POST /api/screens/<id>/frame.
`)
}

func scannerFor(stdin io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	return scanner
}

func ask(scanner *bufio.Scanner, stdout io.Writer, prompt, fallback string) string {
	if prompt != "" {
		fmt.Fprint(stdout, prompt)
	}
	if !scanner.Scan() {
		return fallback
	}
	value := strings.TrimSpace(scanner.Text())
	if value == "" {
		return fallback
	}
	return value
}

// setupCommand detects providers/CLIs, asks for provider, key, model, and the
// lane topology (screens × quadrants + virtual displays, optional combo).
func setupCommand(home string, stdin io.Reader, stdout, stderr io.Writer) int {
	current, _ := settings.Load(home)
	scanner := scannerFor(stdin)
	choices := providers.Detect(home, os.Getenv, exec.LookPath)

	fmt.Fprintln(stdout, "divebar setup")
	fmt.Fprintln(stdout, "\nProviders found:")
	selectable := []providers.Choice{}
	for _, choice := range choices {
		if strings.HasPrefix(choice.Name, "cli:") {
			fmt.Fprintf(stdout, "    %-22s %s\n", choice.Name, choice.Source)
			continue
		}
		selectable = append(selectable, choice)
		status := "needs key"
		mark := "·"
		if choice.Ready {
			status = "ready"
			mark = "✓"
		}
		fmt.Fprintf(stdout, "  %d. %s %-11s %-8s %s\n", len(selectable), mark, choice.Name, status, choice.Source)
	}
	fmt.Fprintf(stdout, "  %d. custom — enter base URL + key + model\n", len(selectable)+1)

	defaultIndex := 1
	for i, choice := range selectable {
		if choice.Ready {
			defaultIndex = i + 1
			break
		}
	}
	pick := ask(scanner, stdout, fmt.Sprintf("Provider [%d]: ", defaultIndex), strconv.Itoa(defaultIndex))
	index, err := strconv.Atoi(pick)
	if err != nil || index < 1 || index > len(selectable)+1 {
		fmt.Fprintln(stderr, "divebar: invalid provider choice")
		return 2
	}
	selected := providers.Choice{Name: "custom"}
	if index <= len(selectable) {
		selected = selectable[index-1]
	} else {
		selected.Name = ask(scanner, stdout, "Provider name: ", "custom")
		selected.BaseURL = ask(scanner, stdout, "Base URL (OpenAI-compatible, e.g. https://api.example.com/v1): ", "")
		selected.Model = ask(scanner, stdout, "Model: ", "")
		if strings.TrimSpace(selected.BaseURL) == "" {
			fmt.Fprintln(stderr, "divebar: base URL is required")
			return 2
		}
	}

	key := providers.ApplyKey(selected, home, os.Getenv)
	if index <= len(selectable) {
		key = ask(scanner, stdout, fmt.Sprintf("API key for %s%s: ", selected.Name, map[bool]string{true: " (enter = keep detected key)"}[key != ""]), key)
	} else {
		key = ask(scanner, stdout, "API key: ", "")
	}
	if key != "" && selected.KeyFile != "" && !strings.HasPrefix(selected.Name, "cli:") && index <= len(selectable) {
		if !filepath.IsAbs(selected.KeyFile) {
			selected.KeyFile = filepath.Join(home, selected.KeyFile)
		}
		if err := os.WriteFile(selected.KeyFile, []byte(strings.TrimSpace(key)+"\n"), 0o600); err != nil {
			fmt.Fprintf(stderr, "divebar: save key: %v\n", err)
		}
	}
	if key == "" && !selected.Ready && selected.Name != "ollama" {
		fmt.Fprintln(stderr, "divebar: no API key; set "+selected.KeyEnv+" or re-run setup")
		return 2
	}
	model := ask(scanner, stdout, "Model ["+defaultModel(selected)+"]: ", defaultModel(selected))
	selected.Model = model

	// Topology: count each screen's quadrants.
	physical := physicalDisplayCount()
	fmt.Fprintf(stdout, "\nTopology — physical screens detected: %d\n", physical)
	quadrants := askInt(scanner, stdout, "Quadrants per screen (1, 2 or 4) [4]: ", current.Quadrants, 1, 16)
	virtual := askInt(scanner, stdout, fmt.Sprintf("Virtual screens [%d]: ", current.VirtualDisplays), current.VirtualDisplays, 0, 16)
	total := (physical + virtual) * quadrants
	fmt.Fprintf(stdout, "  %d screens (%d physical + %d virtual) × %d quadrants = %d async lanes\n", physical+virtual, physical, virtual, quadrants, total)

	// Optional combo route: a second provider saved as model alias "combo".
	comboTarget := ""
	comboPick := ask(scanner, stdout, "Combo: add a second provider as model alias 'combo'? (name or blank = none): ", "")
	if comboTarget = strings.TrimSpace(comboPick); comboTarget != "" {
		for _, choice := range selectable {
			if choice.Name != comboTarget {
				continue
			}
			comboKey := providers.ApplyKey(choice, home, os.Getenv)
			if comboKey == "" {
				comboKey = ask(scanner, stdout, "API key for "+choice.Name+": ", "")
			}
			comboModel := ask(scanner, stdout, "Model for combo ["+defaultModel(choice)+"]: ", defaultModel(choice))
			comboTarget = choice.Name + ":" + comboModel
			writeComboRoute(home, choices, choice, comboModel, comboKey)
			break
		}
	}

	next := current
	next.Provider = selected.Name
	next.Model = selected.Model
	next.Quadrants = quadrants
	next.VirtualDisplays = virtual
	if err := settings.Save(home, next); err != nil {
		fmt.Fprintf(stderr, "divebar: save settings: %v\n", err)
		return 1
	}
	if index > len(selectable) {
		writeCustomRoute(home, selected, key)
	}
	if combo := comboTarget; combo != "" && strings.Contains(combo, ":") {
		alias := map[string]string{"combo": combo}
		if err := updateGatewayConfig(home, nil, alias); err != nil {
			fmt.Fprintf(stderr, "divebar: combo: %v\n", err)
		}
	}
	fmt.Fprintf(stdout, "\nSaved %s\n  provider=%s model=%s\n  topology=%d screens × %d quadrants = %d lanes\n\nRun: divebar go\n",
		settings.Path(home), next.Provider, next.Model, physical+virtual, quadrants, total)
	return 0
}

func defaultModel(choice providers.Choice) string {
	if choice.Model != "" {
		return choice.Model
	}
	switch choice.Name {
	case "openrouter":
		return "deepseek/deepseek-chat"
	case "fireworks":
		return "accounts/fireworks/models/llama-v3p1-8b-instruct"
	default:
		return choice.Name
	}
}

func askInt(scanner *bufio.Scanner, stdout io.Writer, prompt string, fallback, min, max int) int {
	for {
		raw := ask(scanner, stdout, prompt, strconv.Itoa(fallback))
		value, err := strconv.Atoi(raw)
		if err == nil && value >= min && value <= max {
			return value
		}
		if err == nil && value == 0 && min == 0 {
			return 0
		}
		fmt.Fprintf(stdout, "  enter a number between %d and %d\n", min, max)
	}
}

func physicalDisplayCount() int {
	displays, err := lanes.SystemScreens().Displays()
	if err != nil {
		return 0
	}
	return len(displays)
}

func writeComboRoute(home string, all []providers.Choice, choice providers.Choice, model, key string) {
	writeCustomRoute(home, providers.Choice{Name: choice.Name, BaseURL: choice.BaseURL, Model: model, KeyFile: choice.KeyFile}, key)
}

func writeCustomRoute(home string, choice providers.Choice, key string) {
	route := map[string]any{
		"base_url": choice.BaseURL,
		"model":    choice.Model,
	}
	if key != "" {
		route["api_key"] = key
	}
	if choice.KeyFile != "" {
		route["api_key_file"] = choice.KeyFile
	}
	if err := updateGatewayConfig(home, map[string]any{choice.Name: route}, nil); err != nil {
		fmt.Fprintf(os.Stderr, "divebar: gateway config: %v\n", err)
	}
}

func updateGatewayConfig(home string, routes map[string]any, aliases map[string]string) error {
	path := settings.GatewayConfigPath(home)
	config := map[string]any{}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &config)
	}
	if len(routes) > 0 {
		existing, _ := config["routes"].(map[string]any)
		if existing == nil {
			existing = map[string]any{}
		}
		for name, route := range routes {
			existing[name] = route
		}
		config["routes"] = existing
	}
	if len(aliases) > 0 {
		existing, _ := config["model_aliases"].(map[string]any)
		if existing == nil {
			existing = map[string]any{}
		}
		for name, target := range aliases {
			existing[name] = target
		}
		config["model_aliases"] = existing
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

func installCommand(home string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(stderr, "divebar: executable: %v\n", err)
		return 1
	}
	binDir := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		fmt.Fprintf(stderr, "divebar: %v\n", err)
		return 1
	}
	target := filepath.Join(binDir, "divebar")
	if sameFile(exe, target) {
		fmt.Fprintf(stdout, "divebar already installed at %s\n", target)
	} else {
		data, err := os.ReadFile(exe)
		if err != nil {
			fmt.Fprintf(stderr, "divebar: read self: %v\n", err)
			return 1
		}
		if err := os.WriteFile(target, data, 0o755); err != nil {
			fmt.Fprintf(stderr, "divebar: install: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "installed %s\n", target)
	}
	if _, err := os.Stat(settings.Path(home)); errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(stdout, "no config yet — running setup")
		if code := setupCommand(home, stdin, stdout, stderr); code != 0 {
			return code
		}
	}
	fmt.Fprintln(stdout, "next: divebar go")
	return 0
}

func sameFile(a, b string) bool {
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

func goCommand(home string, stdout, stderr io.Writer) int {
	config, err := settings.LoadOrMigrate(home)
	if err != nil {
		fmt.Fprintf(stderr, "divebar: %v\n", err)
		return 1
	}
	if _, err := os.Stat(settings.Path(home)); errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(stderr, "divebar: no config yet — run `divebar setup` (or `divebar install`)")
		return 1
	}
	logs := filepath.Join(settings.Dir(home), "logs")
	if err := os.MkdirAll(logs, 0o755); err != nil {
		fmt.Fprintf(stderr, "divebar: %v\n", err)
		return 1
	}
	for _, remote := range config.Remotes {
		if remote.ModelPort == 0 {
			continue
		}
		localPort := remote.LocalPort
		if localPort == 0 {
			localPort = remotes.DefaultLocalPort(remote.ModelPort)
		}
		if remotes.LocalPortOpen(localPort) {
			continue
		}
		if _, err := remotes.EnsureTunnel(context.Background(), remote); err != nil {
			fmt.Fprintf(stderr, "divebar: remote tunnel %s: %v\n", remote.Name, err)
		} else {
			fmt.Fprintf(stdout, "tunnel   remote %s :%d -> 127.0.0.1:%d\n", remote.Name, remote.ModelPort, localPort)
		}
	}
	gatewayURL := "http://" + config.Listen + "/v1"
	if !healthy(gatewayURL + "/health") {
		if code := spawnSelf(home, "gateway", filepath.Join(logs, "gateway.log"), stdout, stderr); code != 0 {
			return code
		}
		waitHealthy(gatewayURL+"/health", 6*time.Second)
	}
	lanesURL := "http://" + config.LanesListen
	if !healthy(lanesURL + "/api/state") {
		if code := spawnSelf(home, "lanes", filepath.Join(logs, "lanes.log"), stdout, stderr); code != 0 {
			return code
		}
		waitHealthy(lanesURL+"/api/state", 6*time.Second)
	}
	state := fetchState(lanesURL + "/api/state")
	screens := state.Screens
	fmt.Fprintf(stdout, "gateway  %s  provider=%s model=%s\n", gatewayURL, config.Provider, config.Model)
	fmt.Fprintf(stdout, "lanes    %s  screens=%d lanes=%d quadrants=%d virtual=%d\n",
		lanesURL+"/", len(state.Screens), len(state.Lanes), config.Quadrants, config.VirtualDisplays)
	if len(screens) == 0 {
		fmt.Fprintln(stdout, "  no physical screens visible; add virtual screens with POST /api/virtual-displays")
	}
	if !state.Capture {
		fmt.Fprintln(stdout, "  screen capture permission: grant it in System Settings → Screen & System Audio Recording")
	}
	fmt.Fprintf(stdout, "dashboard %s/\n", lanesURL)
	return 0
}

type laneState struct {
	Capture bool `json:"capture"`
	Screens []struct {
		ID string `json:"id"`
	} `json:"screens"`
	Lanes []struct {
		ID string `json:"id"`
	} `json:"lanes"`
}

func fetchState(url string) laneState {
	var state laneState
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Get(url)
	if err != nil {
		return state
	}
	defer resp.Body.Close()
	_ = json.NewDecoder(resp.Body).Decode(&state)
	return state
}

func healthy(url string) bool {
	resp, err := (&http.Client{Timeout: 500 * time.Millisecond}).Get(url)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

func waitHealthy(url string, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if healthy(url) {
			return true
		}
		time.Sleep(150 * time.Millisecond)
	}
	return false
}

func gatewayCommand(home string, args []string, stdout, stderr io.Writer) int {
	config, err := settings.Load(home)
	if err != nil {
		fmt.Fprintf(stderr, "divebar: %v\n", err)
		return 1
	}
	_ = os.Setenv("UNREAL_GATEWAY_LISTEN", config.Listen)
	_ = os.Setenv("UNREAL_GATEWAY_PROVIDER", config.Provider)
	if config.Model != "" {
		_ = os.Setenv("UNREAL_GATEWAY_MODEL", config.Model)
	}
	gatewayConfig := gateway.LoadConfig(os.Getenv, home)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return gateway.Serve(ctx, gatewayConfig, stdout, stderr)
}

func lanesCommand(home string, args []string, stdout, stderr io.Writer) int {
	config, err := settings.Load(home)
	if err != nil {
		fmt.Fprintf(stderr, "divebar: %v\n", err)
		return 1
	}
	listen := config.LanesListen
	if len(args) >= 2 && (args[0] == "-listen" || args[0] == "--listen") {
		listen = args[1]
	}
	remoteScreens := []lanes.RemoteScreen{}
	for _, remote := range config.Remotes {
		if !remote.Screen {
			continue
		}
		device := remotes.Probe(context.Background(), remotes.Candidate{Name: remote.Name, Target: remote.Target()})
		if !device.Online {
			continue
		}
		remoteScreens = append(remoteScreens, lanes.RemoteScreen{
			Name: remote.Name, Target: remote.Target(), Width: device.ScreenW, Height: device.ScreenH,
		})
	}
	manager := lanes.NewManager(lanes.Options{
		Home:            home,
		Screens:         lanes.SystemScreens(),
		GatewayURL:      "http://" + config.Listen + "/v1",
		VirtualDisplays: config.VirtualDisplays,
		Quadrants:       config.Quadrants,
		SystemPrompt:    config.SystemPrompt,
		WhisperModel:    config.WhisperModel,
		RemoteScreens:   remoteScreens,
	})
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return lanes.Serve(ctx, manager, listen, stdout, stderr)
}

func doCommand(home, text string, stdout, stderr io.Writer) int {
	if strings.TrimSpace(text) == "" {
		fmt.Fprintln(stderr, "usage: divebar do <text>")
		return 2
	}
	config, _ := settings.Load(home)
	body, _ := json.Marshal(map[string]any{"text": text})
	response, err := (&http.Client{Timeout: 5 * time.Second}).Post("http://"+config.LanesListen+"/api/command", "application/json", strings.NewReader(string(body)))
	if err != nil {
		fmt.Fprintf(stderr, "divebar: lanes daemon not reachable (%v); run `divebar go`\n", err)
		return 1
	}
	defer response.Body.Close()
	var command struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(response.Body).Decode(&command); err != nil || command.ID == "" {
		fmt.Fprintf(stderr, "divebar: command rejected (%v)\n", err)
		return 1
	}
	return waitCommand(config.LanesListen, command.ID, stdout, stderr)
}

func listenCommand(home string, args []string, stdout, stderr io.Writer) int {
	seconds := 6
	remoteHost := ""
	for i := 0; i < len(args); i++ {
		if args[i] == "--remote" || args[i] == "-remote" {
			if i+1 < len(args) {
				remoteHost = args[i+1]
				i++
			}
			continue
		}
		if n, err := strconv.Atoi(args[i]); err == nil && n > 0 && n <= 60 {
			seconds = n
		}
	}
	if remoteHost != "" {
		config, _ := settings.Load(home)
		target := remoteTarget(config, remoteHost)
		fmt.Fprintf(stdout, "listening remotely %ds on %s…\n", seconds, target)
		audio, err := remotes.CaptureAudio(context.Background(), target, seconds)
		if err != nil {
			fmt.Fprintf(stderr, "divebar: %v\n", err)
			return 1
		}
		response := httpPostAudio("http://"+config.LanesListen+"/api/command", audio)
		if response == nil {
			fmt.Fprintln(stderr, "divebar: lanes daemon not reachable; run `divebar go`")
			return 1
		}
		defer response.Body.Close()
		var command struct {
			ID         string `json:"id"`
			Transcript string `json:"transcript"`
		}
		if err := json.NewDecoder(response.Body).Decode(&command); err != nil || command.ID == "" {
			fmt.Fprintf(stderr, "divebar: remote audio rejected (%v)\n", err)
			return 1
		}
		if command.Transcript != "" {
			fmt.Fprintf(stdout, "heard: %s\n", command.Transcript)
		}
		return waitCommand(config.LanesListen, command.ID, stdout, stderr)
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		fmt.Fprintln(stderr, "divebar: ffmpeg not found")
		return 1
	}
	config, _ := settings.Load(home)
	file, err := os.CreateTemp("", "divebar-listen-*.wav")
	if err != nil {
		fmt.Fprintf(stderr, "divebar: %v\n", err)
		return 1
	}
	path := file.Name()
	file.Close()
	defer os.Remove(path)
	fmt.Fprintf(stdout, "listening %ds…\n", seconds)
	record := exec.Command(ffmpeg, "-y", "-loglevel", "error", "-f", "avfoundation", "-i", ":1", "-t", strconv.Itoa(seconds), "-ar", "16000", "-ac", "1", path)
	if out, err := record.CombinedOutput(); err != nil {
		fmt.Fprintf(stderr, "divebar: record failed: %v: %s\n", err, strings.TrimSpace(string(out)))
		return 1
	}
	audio, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(stderr, "divebar: %v\n", err)
		return 1
	}
	request, _ := http.NewRequest(http.MethodPost, "http://"+config.LanesListen+"/api/command", bytes.NewReader(audio))
	request.Header.Set("Content-Type", "audio/wav")
	response, err := (&http.Client{Timeout: 120 * time.Second}).Do(request)
	if err != nil {
		fmt.Fprintf(stderr, "divebar: lanes daemon not reachable (%v); run `divebar go`\n", err)
		return 1
	}
	defer response.Body.Close()
	var command struct {
		ID         string `json:"id"`
		Transcript string `json:"transcript"`
	}
	if err := json.NewDecoder(response.Body).Decode(&command); err != nil || command.ID == "" {
		var failure struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		fmt.Fprintf(stderr, "divebar: %s\n", failure.Error.Message)
		return 1
	}
	if command.Transcript != "" {
		fmt.Fprintf(stdout, "heard: %s\n", command.Transcript)
	}
	return waitCommand(config.LanesListen, command.ID, stdout, stderr)
}

func waitCommand(listen, id string, stdout, stderr io.Writer) int {
	client := &http.Client{Timeout: 5 * time.Second}
	deadline := time.Now().Add(3 * time.Minute)
	shown := 0
	for time.Now().Before(deadline) {
		response, err := client.Get("http://" + listen + "/api/command/" + id)
		if err != nil {
			fmt.Fprintf(stderr, "divebar: poll: %v\n", err)
			return 1
		}
		var command struct {
			Status      string `json:"status"`
			Error       string `json:"error"`
			Answer      string `json:"answer"`
			Assignments []struct {
				LaneID      string `json:"lane_id"`
				Instruction string `json:"instruction"`
			} `json:"assignments"`
			Results []struct {
				LaneID string `json:"lane_id"`
				Reply  string `json:"reply"`
				Error  string `json:"error"`
			} `json:"results"`
			Usage struct {
				TotalTokens int `json:"total_tokens"`
			} `json:"usage"`
		}
		err = json.NewDecoder(response.Body).Decode(&command)
		response.Body.Close()
		if err == nil {
			if shown == 0 && len(command.Assignments) > 0 {
				for _, item := range command.Assignments {
					fmt.Fprintf(stdout, "→ %s: %s\n", item.LaneID, item.Instruction)
				}
				shown = 1
			}
			if command.Status == "done" {
				for _, result := range command.Results {
					line := result.Reply
					if result.Error != "" {
						line = "error: " + result.Error
					}
					fmt.Fprintf(stdout, "  %s: %s\n", result.LaneID, strings.TrimSpace(line))
				}
				fmt.Fprintf(stdout, "\n%s\n(%d tokens)\n", command.Answer, command.Usage.TotalTokens)
				return 0
			}
			if command.Status == "error" {
				fmt.Fprintf(stderr, "divebar: %s\n", command.Error)
				return 1
			}
		}
		time.Sleep(400 * time.Millisecond)
	}
	fmt.Fprintln(stderr, "divebar: command timed out")
	return 1
}

func configCommand(home string, args []string, stdout, stderr io.Writer) int {
	config, err := settings.LoadOrMigrate(home)
	if err != nil {
		fmt.Fprintf(stderr, "divebar: %v\n", err)
		return 1
	}
	if len(args) == 0 || args[0] == "show" {
		data, _ := json.MarshalIndent(config, "", "  ")
		fmt.Fprintln(stdout, string(data))
		return 0
	}
	if args[0] == "path" {
		fmt.Fprintln(stdout, settings.Path(home))
		return 0
	}
	if args[0] != "set" || len(args) < 3 {
		fmt.Fprintln(stderr, "usage: divebar config set <key> <value>")
		return 2
	}
	key, value := args[1], strings.Join(args[2:], " ")
	switch key {
	case "provider":
		config.Provider = value
	case "model":
		config.Model = value
	case "listen":
		config.Listen = value
	case "lanes_listen":
		config.LanesListen = value
	case "virtual_displays":
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 || n > 16 {
			fmt.Fprintln(stderr, "divebar: virtual_displays must be 0..16")
			return 2
		}
		config.VirtualDisplays = n
	case "quadrants":
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 16 {
			fmt.Fprintln(stderr, "divebar: quadrants must be 1..16")
			return 2
		}
		config.Quadrants = n
	case "system_prompt":
		config.SystemPrompt = value
	case "whisper_model":
		config.WhisperModel = value
	case "inference_mode":
		mode := strings.ToLower(strings.TrimSpace(value))
		if mode != "local" && mode != "remote" {
			fmt.Fprintln(stderr, "divebar: inference_mode must be local or remote")
			return 2
		}
		config.InferenceMode = mode
	case "cairn_port":
		if n, err := strconv.Atoi(value); err == nil && n > 0 && n < 65536 {
			config.Cairn.Port = n
		} else {
			fmt.Fprintln(stderr, "divebar: cairn_port must be 1..65535")
			return 2
		}
	case "cairn_dir":
		config.Cairn.Dir = value
	case "cairn_workers":
		if n, err := strconv.Atoi(value); err == nil && n >= 0 {
			config.Cairn.Workers = n
		} else {
			fmt.Fprintln(stderr, "divebar: cairn_workers must be >= 0 (0 = quadrants x displays)")
			return 2
		}
	case "cairn_enabled":
		config.Cairn.Enabled = value == "1" || strings.EqualFold(value, "true") || strings.EqualFold(value, "on")
	case "cairn_autostart":
		config.Cairn.Autostart = value == "1" || strings.EqualFold(value, "true") || strings.EqualFold(value, "on")
	case "skydive_enabled":
		config.Skydive.Enabled = value == "1" || strings.EqualFold(value, "true") || strings.EqualFold(value, "on")
	case "skydive_variant":
		if n, err := strconv.Atoi(value); err == nil && n >= 0 {
			config.Skydive.Variant = n
		} else {
			fmt.Fprintln(stderr, "divebar: skydive_variant must be >= 0")
			return 2
		}
	case "skydive_admin":
		config.Skydive.AdminListen = value
	case "skydive_cert":
		config.Skydive.Cert = value
	case "skydive_key":
		config.Skydive.Key = value
	case "skydive_log":
		config.Skydive.Log = value
	case "skydive_dc_log":
		config.Skydive.DCLog = value
	case "skydive_binary":
		config.Skydive.Binary = value
	case "skydive_restart":
		config.Skydive.Restart = value
	case "screencontroller_port":
		if n, err := strconv.Atoi(value); err == nil && n > 0 && n < 65536 {
			config.Screencontroller.Port = n
			config.Screencontroller.Listen = fmt.Sprintf("127.0.0.1:%d", n)
		} else {
			fmt.Fprintln(stderr, "divebar: screencontroller_port must be 1..65535")
			return 2
		}
	case "preflight_auto":
		config.Preflight.Auto = value == "1" || strings.EqualFold(value, "true") || strings.EqualFold(value, "on")
	default:
		fmt.Fprintf(stderr, "divebar: unknown key %q\n", key)
		return 2
	}
	if err := settings.Save(home, config); err != nil {
		fmt.Fprintf(stderr, "divebar: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "%s=%s\n", key, value)
	return 0
}

func modelCommand(home string, args []string, stdout, stderr io.Writer) int {
	config, _ := settings.Load(home)
	path := settings.SelectionPath(home)
	selection := gateway.LoadSelection(path)
	if len(args) == 0 {
		current := config.Provider + ":" + config.Model
		if selection.Provider != "" || selection.Model != "" {
			current = selection.Provider + ":" + selection.Model + " (pinned)"
		}
		fmt.Fprintln(stdout, current)
		return 0
	}
	value := strings.TrimSpace(args[0])
	if value == "reset" || value == "off" {
		_ = gateway.SaveSelection(path, gateway.Selection{})
		fmt.Fprintln(stdout, "model pin cleared")
		return 0
	}
	provider := config.Provider
	model := value
	if name, rest, ok := strings.Cut(value, ":"); ok && rest != "" {
		provider, model = name, rest
	}
	if err := gateway.SaveSelection(path, gateway.Selection{Provider: provider, Model: model}); err != nil {
		fmt.Fprintf(stderr, "divebar: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "model -> %s:%s (saved)\n", provider, model)
	return 0
}

func providersCommand(home string, stdout io.Writer) int {
	for _, choice := range providers.Detect(home, os.Getenv, exec.LookPath) {
		if strings.HasPrefix(choice.Name, "cli:") {
			fmt.Fprintf(stdout, "%-12s %s\n", choice.Name, choice.Source)
			continue
		}
		state := "needs key"
		if choice.Ready {
			state = "ready"
		}
		fmt.Fprintf(stdout, "%-12s %-8s %s\n", choice.Name, state, choice.Source)
	}
	return 0
}

func spawnSelf(home, subcommand, logPath string, stdout, stderr io.Writer) int {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(stderr, "divebar: executable: %v\n", err)
		return 1
	}
	file, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		fmt.Fprintf(stderr, "divebar: log: %v\n", err)
		return 1
	}
	defer file.Close()
	cmd := exec.Command(exe, subcommand)
	cmd.Env = os.Environ()
	cmd.Stdout = file
	cmd.Stderr = file
	detach(cmd)
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(stderr, "divebar: start %s: %v\n", subcommand, err)
		return 1
	}
	fmt.Fprintf(stdout, "started %s (pid %d, log %s)\n", subcommand, cmd.Process.Pid, logPath)
	return 0
}

func preflightCommand(home string, args []string, stdout, stderr io.Writer) int {
	wantJSON := false
	wait := false
	force := false
	for _, a := range args {
		switch a {
		case "--json":
			wantJSON = true
		case "--wait":
			wait = true
		case "--refresh":
			wait = true
			force = true
		}
	}
	cfg, _ := settings.LoadOrMigrate(home)
	if !wait {
		if cached := preflight.Cached(home); cached != nil {
			cached.InferenceMode = cfg.InferenceMode
			if wantJSON {
				data, _ := json.MarshalIndent(cached, "", "  ")
				fmt.Fprintln(stdout, string(data))
			} else {
				fmt.Fprint(stdout, cached.String())
			}
			// refresh in the background so the next call is fresh
			preflight.RefreshAsync(home, false)
			return 0
		}
	}
	report := preflight.RunWithOptions(home, force)
	report.InferenceMode = cfg.InferenceMode
	_ = os.MkdirAll(settings.Dir(home), 0o755)
	if data, err := json.MarshalIndent(report, "", "  "); err == nil {
		_ = os.WriteFile(settings.PreflightPath(home), data, 0o644)
	}
	if wantJSON {
		data, _ := json.MarshalIndent(report, "", "  ")
		fmt.Fprintln(stdout, string(data))
	} else {
		fmt.Fprint(stdout, report.String())
	}
	return 0
}

// startupSync runs at CLI startup: config coalesce + Cairn runtime derivation
// are synchronous and cheap (<10ms). Preflight (SSH/CLI/model sus) is async:
// goroutine for long-running daemons, detached background process otherwise,
// so short-lived commands never wait and still leave a fresh report.
func startupSync(home, command string) {
	cfg, err := settings.LoadOrMigrate(home)
	if err != nil {
		return
	}
	_, _ = cairncfg.Sync(home, cfg)
	if !cfg.Preflight.Auto {
		return
	}
	switch command {
	case "preflight", "sus":
		return
	case "go", "gateway", "lanes", "screencontroller":
		preflight.RefreshAsync(home, false)
	default:
		if exe, err := os.Executable(); err == nil {
			cmd := exec.Command(exe, "preflight", "--wait")
			detach(cmd)
			cmd.Stdout, cmd.Stderr, cmd.Stdin = nil, nil, nil
			if cmd.Start() == nil {
				_ = cmd.Process.Release()
			}
		}
	}
}

func topologyCommand(home string, args []string, stdout, stderr io.Writer) int {
	cfg, err := settings.LoadOrMigrate(home)
	if err != nil {
		fmt.Fprintf(stderr, "divebar: %v\n", err)
		return 1
	}
	topo := map[string]any{
		"window": "one window id per run (stable forever for the run)",
		"policy": map[string]any{
			"one_lane_per_quadrant": true, "quadrants_per_display": cfg.Quadrants,
			"displays":        cfg.Displays(),
			"virtual":         cfg.VirtualDisplays,
			"lanes":           cfg.Lanes(),
			"picking":         "per turn; explicit (display,quadrant) else pointer -> display/quadrant; fallback main display Q0",
			"pointer_cache":   "250ms",
			"topology_resync": "startup, display change, virtual display change",
			"writer_lock":     "local host (window buffer owner); look does not lock; click/insert/plan do",
			"plan_model":      "Halo (Qwen4 UD-Q4_K_XL) - read-only crop, writes back, drops cache",
			"doer_model":      "M3/M5 9B abliterated Q4 (-np 1, loopback)",
		},
		"machines": map[string]any{"local": "host-window + writer lock (M3)", "mac1": "doer panel (M5)", "halo/amd": "plan model (Qwen4)"},
	}
	// If lanes daemon is running, include live topology from it.
	if resp, err := http.Get("http://" + cfg.LanesListen + "/api/topology"); err == nil {
		defer resp.Body.Close()
		var live map[string]any
		if json.NewDecoder(resp.Body).Decode(&live) == nil {
			topo["live"] = live
		}
	}
	data, _ := json.MarshalIndent(topo, "", "  ")
	fmt.Fprintln(stdout, string(data))
	return 0
}
