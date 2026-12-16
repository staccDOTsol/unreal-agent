// Package settings stores the unified local unreal-agent configuration in
// ~/.unreal-agent/config.json. It is the single source of truth for the CLI,
// gateway, lanes, Cairn swarm and the Skydive hijack engine.
package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// Settings is the unified local configuration.
type Settings struct {
	Provider         string                 `json:"provider"`
	Model            string                 `json:"model"`
	Listen           string                 `json:"listen"`
	LanesListen      string                 `json:"lanes_listen"`
	VirtualDisplays  int                    `json:"virtual_displays"`
	Quadrants        int                    `json:"quadrants"`
	SystemPrompt     string                 `json:"system_prompt,omitempty"`
	WhisperModel     string                 `json:"whisper_model,omitempty"`
	InferenceMode    string                 `json:"inference_mode,omitempty"` // local | remote
	Remotes          []RemoteConfig         `json:"remotes,omitempty"`
	Skydive          SkydiveConfig          `json:"skydive"`
	Cairn            CairnConfig            `json:"cairn"`
	Screencontroller ScreencontrollerConfig `json:"screencontroller"`
	Preflight        PreflightConfig        `json:"preflight"`
}

// RemoteConfig describes one SSH-reachable physical machine whose screens,
// microphone, GPU, or local model server this machine may use.
type RemoteConfig struct {
	Name      string `json:"name"`
	Host      string `json:"host,omitempty"` // defaults to Name
	User      string `json:"user,omitempty"`
	Port      int    `json:"port,omitempty"`
	Screen    bool   `json:"screen,omitempty"`
	Mic       bool   `json:"mic,omitempty"`
	Model     string `json:"model,omitempty"`
	ModelPort int    `json:"model_port,omitempty"` // remote local-model port (11434/8080/8000)
	LocalPort int    `json:"local_port,omitempty"` // local SSH tunnel port
}

// SkydiveConfig configures the hijacked Skydive realtime engine.
type SkydiveConfig struct {
	Enabled     bool   `json:"enabled"`
	Cert        string `json:"cert,omitempty"`
	Key         string `json:"key,omitempty"`
	AdminListen string `json:"admin_listen,omitempty"`
	Variant     int    `json:"variant,omitempty"` // pinned session.created variant
	Log         string `json:"log,omitempty"`
	DCLog       string `json:"dc_log,omitempty"`
	Binary      string `json:"binary,omitempty"`
	Restart     string `json:"restart,omitempty"`
}

// CairnConfig configures the coordinated fact/intent/hint swarm.
type CairnConfig struct {
	Enabled   bool   `json:"enabled"`
	Dir       string `json:"dir,omitempty"` // repo root containing cairn/pyproject.toml or pyproject.toml
	Port      int    `json:"port,omitempty"`
	DBPath    string `json:"db_path,omitempty"`
	StateDir  string `json:"state_dir,omitempty"`
	Workers   int    `json:"workers,omitempty"` // 0 = quadrants * displays
	Autostart bool   `json:"autostart,omitempty"`
}

// ScreencontrollerConfig configures the loopback screen-capture service deployed
// to LAN SSH Macs.
type ScreencontrollerConfig struct {
	Listen string   `json:"listen,omitempty"`
	Port   int      `json:"port,omitempty"`
	Hosts  []string `json:"hosts,omitempty"`
}

// PreflightConfig configures the async startup sus.
type PreflightConfig struct {
	Auto      bool `json:"auto,omitempty"`
	TimeoutMs int  `json:"timeout_ms,omitempty"`
}

// Target returns the ssh destination for the remote.
func (r RemoteConfig) Target() string {
	name := strings.TrimSpace(r.Name)
	if name == "" {
		name = strings.TrimSpace(r.Host)
	}
	if strings.TrimSpace(r.User) != "" && !strings.Contains(name, "@") {
		name = strings.TrimSpace(r.User) + "@" + name
	}
	return name
}

// Dir returns the config directory (~/.unreal-agent).
func Dir(home string) string {
	if strings.TrimSpace(home) == "" {
		home, _ = os.UserHomeDir()
	}
	return filepath.Join(home, ".unreal-agent")
}

// Path returns the config file path.
func Path(home string) string { return filepath.Join(Dir(home), "config.json") }

// SelectionPath returns the model-selection file shared with the gateway.
func SelectionPath(home string) string { return filepath.Join(Dir(home), "selection.json") }

// GatewayConfigPath returns the optional gateway config file.
func GatewayConfigPath(home string) string { return filepath.Join(Dir(home), "gateway.json") }

// PreflightPath returns the cached preflight report path.
func PreflightPath(home string) string { return filepath.Join(Dir(home), "preflight.json") }

// CairnStateDir returns the runtime state directory for Cairn.
func (s Settings) CairnStateDir(home string) string {
	if strings.TrimSpace(s.Cairn.StateDir) != "" {
		return s.Cairn.StateDir
	}
	return filepath.Join(Dir(home), "cairn")
}

// CairnDBPath returns the sqlite path for the Cairn server.
func (s Settings) CairnDBPath(home string) string {
	if strings.TrimSpace(s.Cairn.DBPath) != "" {
		return s.Cairn.DBPath
	}
	return filepath.Join(s.CairnStateDir(home), "cairn.db")
}

// CairnServerURL returns the local Cairn server URL.
func (s Settings) CairnServerURL() string {
	port := s.Cairn.Port
	if port <= 0 {
		port = 8099
	}
	return "http://127.0.0.1:" + itoa(port)
}

// Displays returns the number of displays in the standard topology:
// one physical display minimum plus the configured virtual displays.
func (s Settings) Displays() int {
	return 1 + maxInt(0, s.VirtualDisplays)
}

// Lanes returns the logical lane budget: one lane per quadrant per display.
func (s Settings) Lanes() int {
	q := s.Quadrants
	if q <= 0 {
		q = 4
	}
	return q * s.Displays()
}

// ResolveCairnDir finds the directory that contains pyproject.toml for `uv run --project`.
func (s Settings) ResolveCairnDir(home string) string {
	if v := strings.TrimSpace(os.Getenv("DIVEBAR_CAIRN_DIR")); v != "" {
		return normalizeCairnDir(v)
	}
	var candidates []string
	if strings.TrimSpace(s.Cairn.Dir) != "" {
		candidates = append(candidates, s.Cairn.Dir)
	}
	if home != "" {
		candidates = append(candidates,
			filepath.Join(home, "cairn", "cairn"),
			filepath.Join(home, "cairn"),
			filepath.Join(home, "unreal-agent", "third_party", "cairn", "cairn"),
			filepath.Join(home, "unreal-agent", "third_party", "cairn"),
		)
	}
	candidates = append(candidates,
		filepath.Join("third_party", "cairn", "cairn"),
		filepath.Join("third_party", "cairn"),
	)
	for _, candidate := range candidates {
		if _, err := os.Stat(filepath.Join(candidate, "pyproject.toml")); err == nil {
			abs, _ := filepath.Abs(candidate)
			return abs
		}
	}
	return ""
}

func normalizeCairnDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if _, err := os.Stat(filepath.Join(dir, "pyproject.toml")); err == nil {
		abs, _ := filepath.Abs(dir)
		return abs
	}
	nested := filepath.Join(dir, "cairn")
	if _, err := os.Stat(filepath.Join(nested, "pyproject.toml")); err == nil {
		abs, _ := filepath.Abs(nested)
		return abs
	}
	return dir
}

// Defaults returns the default configuration.
func Defaults() Settings {
	home, _ := os.UserHomeDir()
	return Settings{
		Provider:        "deepseek",
		Model:           "",
		Listen:          "127.0.0.1:8484",
		LanesListen:     "127.0.0.1:8494",
		VirtualDisplays: 1,
		Quadrants:       4,
		InferenceMode:   "local",
		Skydive: SkydiveConfig{
			Enabled:     true,
			AdminListen: "127.0.0.1:8599",
			Variant:     130,
			Log:         "/tmp/sky_engine.log",
			DCLog:       "/tmp/sky_dc.log",
			Binary:      filepath.Join(home, ".unreal-agent", "bin", "skyengine"),
			Restart:     "/tmp/restart_engine.sh",
		},
		Cairn: CairnConfig{
			Enabled:   true,
			Port:      8099,
			StateDir:  filepath.Join(home, ".unreal-agent", "cairn"),
			Autostart: false,
		},
		Screencontroller: ScreencontrollerConfig{
			Listen: "127.0.0.1:8790",
			Port:   8790,
		},
		Preflight: PreflightConfig{Auto: true, TimeoutMs: 8000},
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// Load reads config.json, filling defaults for missing fields. A missing file
// is not an error.
func Load(home string) (Settings, error) {
	value := Defaults()
	data, err := os.ReadFile(Path(home))
	if err != nil {
		if os.IsNotExist(err) {
			return value, nil
		}
		return value, err
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return Defaults(), err
	}
	normalize(&value)
	return value, nil
}

func normalize(v *Settings) {
	d := Defaults()
	if v.Provider == "" {
		v.Provider = d.Provider
	}
	if v.Listen == "" {
		v.Listen = d.Listen
	}
	if v.LanesListen == "" {
		v.LanesListen = d.LanesListen
	}
	if v.Quadrants <= 0 {
		v.Quadrants = d.Quadrants
	}
	if v.VirtualDisplays < 0 {
		v.VirtualDisplays = 0
	}
	if v.InferenceMode == "" {
		v.InferenceMode = d.InferenceMode
	}
	if v.Skydive.AdminListen == "" {
		v.Skydive.AdminListen = d.Skydive.AdminListen
	}
	if v.Skydive.Variant == 0 {
		v.Skydive.Variant = d.Skydive.Variant
	}
	if v.Skydive.Log == "" {
		v.Skydive.Log = d.Skydive.Log
	}
	if v.Skydive.DCLog == "" {
		v.Skydive.DCLog = d.Skydive.DCLog
	}
	if v.Skydive.Binary == "" {
		v.Skydive.Binary = d.Skydive.Binary
	}
	if v.Skydive.Restart == "" {
		v.Skydive.Restart = d.Skydive.Restart
	}
	if v.Cairn.Port == 0 {
		v.Cairn.Port = d.Cairn.Port
	}
	if v.Cairn.StateDir == "" {
		v.Cairn.StateDir = d.Cairn.StateDir
	}
	if v.Screencontroller.Listen == "" {
		v.Screencontroller.Listen = d.Screencontroller.Listen
	}
	if v.Screencontroller.Port == 0 {
		v.Screencontroller.Port = d.Screencontroller.Port
	}
	if v.Preflight.TimeoutMs == 0 {
		v.Preflight.TimeoutMs = d.Preflight.TimeoutMs
	}
}

// LoadOrMigrate loads config.json, coalescing legacy scattered config files into
// it and writing the merged file back. Safe to call on every startup.
func LoadOrMigrate(home string) (Settings, error) {
	value, err := Load(home)
	if err != nil {
		return value, err
	}
	changed := false
	if _, statErr := os.Stat(Path(home)); os.IsNotExist(statErr) {
		changed = true
	}
	// Legacy: ~/.unreal-agent/cairn/port
	legacyPort := filepath.Join(value.CairnStateDir(home), "port")
	if data, err := os.ReadFile(legacyPort); err == nil {
		var port int
		if _, err := jsonNumber(strings.TrimSpace(string(data)), &port); err == nil && port > 0 && value.Cairn.Port == 0 {
			value.Cairn.Port = port
			changed = true
		}
	}
	// Legacy: old standalone skydive-hijack dir -> remember cert/key if present
	legacyDir := filepath.Join(home, "Documents", "Skydive", "skydive-hijack")
	if _, err := os.Stat(legacyDir); err == nil && value.Skydive.Cert == "" {
		// defaults are resolved at engine start; nothing to copy
	}
	if changed {
		_ = Save(home, value)
	}
	return value, nil
}

func jsonNumber(s string, out *int) (bool, error) {
	n := 0
	if s == "" {
		return false, os.ErrInvalid
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false, os.ErrInvalid
		}
		n = n*10 + int(c-'0')
	}
	*out = n
	return true, nil
}

// Save writes config.json atomically.
func Save(home string, value Settings) error {
	if err := os.MkdirAll(Dir(home), 0o755); err != nil {
		return err
	}
	normalize(&value)
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	path := Path(home)
	partial := path + ".tmp"
	if err := os.WriteFile(partial, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(partial, path)
}
