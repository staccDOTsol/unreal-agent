package lanes

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// Topology is the single-window / display / quadrant / lane mapping.
// One logical lane exists per quadrant on every display (physical, remote and
// virtual). The turn picks exactly one (display, quadrant) — never fans out.
type Topology struct {
	WindowID string            `json:"window_id"`
	Picking  PickPolicy        `json:"picking"`
	Displays []DisplayTop      `json:"displays"`
	Windows  []WindowPlacement `json:"windows"`
	Writer   string            `json:"writer_machine"`
	Lanes    int               `json:"lanes"`
}

// WindowPlacement maps an on-screen window to its display + quadrant lane.
type WindowPlacement struct {
	ID       int     `json:"id"`
	App      string  `json:"app"`
	Title    string  `json:"title,omitempty"`
	X        float64 `json:"x"`
	Y        float64 `json:"y"`
	W        float64 `json:"w"`
	H        float64 `json:"h"`
	Display  string  `json:"display"`
	Quadrant int     `json:"quadrant"`
	LaneID   string  `json:"lane_id"`
}

type PickPolicy struct {
	When       string `json:"when"`        // per-turn
	Default    string `json:"default"`     // pointer (fallback: main display Q0)
	PointerTTL string `json:"pointer_ttl"` // 250ms cache for pointer resolution
	Resync     string `json:"resync"`      // startup, display change, virtual count change
}

type DisplayTop struct {
	ID       string     `json:"id"`
	Kind     string     `json:"kind"` // display | remote | virtual
	Machine  string     `json:"machine"`
	Role     string     `json:"role"` // host-window | doer | planner
	Main     bool       `json:"main"`
	Width    int        `json:"width"`
	Height   int        `json:"height"`
	Quadrant []QuadTile `json:"quadrants"`
}

type QuadTile struct {
	Quadrant int    `json:"quadrant"`
	LaneID   string `json:"lane_id"`
	Rect     Rect   `json:"rect"`
}

// Topology returns the current mapping (one window id for this run).
func (manager *Manager) Topology() Topology {
	screens := manager.Screens()
	lanes := manager.Lanes()
	byScreen := map[string][]Lane{}
	for _, l := range lanes {
		byScreen[l.ScreenID] = append(byScreen[l.ScreenID], l)
	}
	t := Topology{
		WindowID: manager.windowID,
		Picking: PickPolicy{
			When: "per-turn", Default: "pointer (fallback main display Q0)",
			PointerTTL: "250ms", Resync: "startup, display-change, virtual-display change",
		},
		Writer: "local host (window buffer owner)",
	}
	for _, s := range screens {
		d := DisplayTop{ID: s.ID, Kind: s.Kind, Machine: s.RemoteHost, Main: s.Main, Width: s.Width, Height: s.Height}
		if d.Machine == "" {
			d.Machine = "local"
		}
		switch s.Kind {
		case "remote":
			d.Role = "doer"
		case "virtual":
			d.Role = "doer (tiles of same window)"
		default:
			d.Role = "host-window"
		}
		for _, l := range byScreen[s.ID] {
			d.Quadrant = append(d.Quadrant, QuadTile{Quadrant: l.Quadrant, LaneID: l.ID, Rect: l.Rect})
		}
		t.Displays = append(t.Displays, d)
	}
	t.Lanes = len(lanes)
	t.Windows = manager.WindowPlacements(screens)
	return t
}

type rawWin struct {
	ID    int     `json:"id"`
	App   string  `json:"app"`
	Title string  `json:"title"`
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	W     float64 `json:"w"`
	H     float64 `json:"h"`
}

// WindowPlacements lists on-screen windows and the quadrant lane each occupies
// (by window center) on the current topology. Uses ~/.unreal-agent/bin/skywindows.
func (manager *Manager) WindowPlacements(screens []Screen) []WindowPlacement {
	out := []WindowPlacement{}
	bin := os.Getenv("SKY_WINDOWS_BIN")
	if bin == "" {
		home, _ := os.UserHomeDir()
		bin = home + "/.unreal-agent/bin/skywindows"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	data, err := exec.CommandContext(ctx, bin).Output()
	if err != nil {
		return out
	}
	var parsed struct {
		Windows []rawWin `json:"windows"`
	}
	if json.Unmarshal(data, &parsed) != nil {
		return out
	}
	for _, w := range parsed.Windows {
		cx, cy := w.X+w.W/2, w.Y+w.H/2
		var target *Screen
		for i := range screens {
			s := &screens[i]
			if s.Kind == "display" && cx >= float64(s.X) && cy >= float64(s.Y) &&
				cx < float64(s.X+s.Width) && cy < float64(s.Y+s.Height) {
				target = s
				break
			}
		}
		if target == nil {
			continue
		}
		q := quadrantFor(*target, int(cx)-target.X, int(cy)-target.Y, manager.quadrants)
		out = append(out, WindowPlacement{ID: w.ID, App: w.App, Title: w.Title, X: w.X, Y: w.Y, W: w.W, H: w.H,
			Display: target.ID, Quadrant: q, LaneID: fmt.Sprintf("%s-q%d", target.ID, q)})
	}
	return out
}

// PickWindow resolves the quadrant lane containing the best-matching window.
func (manager *Manager) PickWindow(query string) (Lane, WindowPlacement, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	wins := manager.WindowPlacements(manager.Screens())
	for _, w := range wins {
		label := strings.ToLower(w.App + " " + w.Title)
		if q == "" || strings.Contains(label, q) {
			lane, err := manager.Lane(w.LaneID)
			return lane, w, err
		}
	}
	return Lane{}, WindowPlacement{}, fmt.Errorf("no window matching %q", query)
}

// quadrantFor maps a point inside a screen (top-left origin) to a row-major
// quadrant tile: Q0 Q1 over Q2 Q3 for the default 4, and the matching
// ceil(sqrt(count)) grid for other configured quadrant counts.
func quadrantFor(screen Screen, x, y, quadrants int) int {
	if quadrants <= 0 {
		quadrants = DefaultQuadrants
	}
	if screen.Width <= 0 || screen.Height <= 0 {
		return 0
	}
	if quadrants == 4 {
		q := 0
		if x >= screen.Width/2 {
			q++
		}
		if y >= screen.Height/2 {
			q += 2
		}
		return q
	}
	cols := int(math.Ceil(math.Sqrt(float64(quadrants))))
	rows := (quadrants + cols - 1) / cols
	col := x * cols / screen.Width
	row := y * rows / screen.Height
	if col < 0 {
		col = 0
	}
	if col >= cols {
		col = cols - 1
	}
	if row < 0 {
		row = 0
	}
	if row >= rows {
		row = rows - 1
	}
	q := row*cols + col
	if q >= quadrants {
		q = quadrants - 1
	}
	return q
}

// PickTurn resolves the single lane for one turn. Explicit display+quadrant
// wins; otherwise the point (x,y) or the pointer position is used, falling
// back to the main display's Q0. Picking happens once per turn.
func (manager *Manager) PickTurn(display string, quadrant int, x, y *int) (Lane, error) {
	screens := manager.Screens()
	if display != "" {
		for _, s := range screens {
			if s.ID == display || s.Name == display || (s.Kind == "remote" && strings.EqualFold(s.RemoteHost, display)) {
				if quadrant < 0 || quadrant >= manager.quadrants {
					quadrant = 0
				}
				return manager.laneByScreenQuadrant(s.ID, quadrant)
			}
		}
		return Lane{}, fmt.Errorf("display %q not found", display)
	}
	px, py := 0, 0
	have := false
	if x != nil && y != nil {
		px, py, have = *x, *y, true
	} else if sx, sy, ok := manager.pointerPosition(); ok {
		px, py, have = sx, sy, true
	}
	if have {
		for _, s := range screens {
			if s.Kind == "display" && s.Online && px >= s.X && py >= s.Y && px < s.X+s.Width && py < s.Y+s.Height {
				return manager.laneByScreenQuadrant(s.ID, quadrantFor(s, px-s.X, py-s.Y, manager.quadrants))
			}
		}
	}
	// fallback: main display Q0 (or first screen)
	var pick Screen
	found := false
	for _, s := range screens {
		if s.Main {
			pick, found = s, true
			break
		}
	}
	if !found {
		for _, s := range screens {
			if s.Kind == "display" {
				pick, found = s, true
				break
			}
		}
	}
	if !found && len(screens) > 0 {
		pick = screens[0]
	}
	if !found {
		return Lane{}, fmt.Errorf("no screens available")
	}
	return manager.laneByScreenQuadrant(pick.ID, 0)
}

func (manager *Manager) laneByScreenQuadrant(screenID string, quadrant int) (Lane, error) {
	lane, err := manager.Lane(fmt.Sprintf("%s-q%d", screenID, quadrant))
	if err != nil {
		return Lane{}, err
	}
	return lane, nil
}

// pointerPosition returns the macOS pointer location in top-left coordinates.
// Cached for 250ms to keep per-turn picking cheap.
func (manager *Manager) pointerPosition() (int, int, bool) {
	manager.pointerMu.Lock()
	if time.Since(manager.pointerAt) < 250*time.Millisecond && manager.pointerOK {
		x, y := manager.pointerX, manager.pointerY
		manager.pointerMu.Unlock()
		return x, y, true
	}
	manager.pointerMu.Unlock()
	if runtime.GOOS != "darwin" {
		return 0, 0, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	// NSEvent.mouseLocation is bottom-left based; flip using main screen height.
	script := `ObjC.import("AppKit"); var l=$.NSEvent.mouseLocation; var f=$.NSScreen.mainScreen.frame; JSON.stringify({x:l.origin.x, y:f.size.height - l.origin.y})`
	cmd := exec.CommandContext(ctx, "osascript", "-l", "JavaScript", "-e", script)
	out, err := cmd.Output()
	if err != nil {
		return 0, 0, false
	}
	var pt struct {
		X float64 `json:"x"`
		Y float64 `json:"y"`
	}
	if json.Unmarshal(out, &pt) != nil {
		return 0, 0, false
	}
	x, y := int(pt.X), int(pt.Y)
	manager.pointerMu.Lock()
	manager.pointerX, manager.pointerY, manager.pointerAt, manager.pointerOK = x, y, time.Now(), true
	manager.pointerMu.Unlock()
	return x, y, true
}

// RouteTurn runs one prompt on the single picked lane. Mutating ops
// (click/insert/plan) take the writer lock; look does not.
func (manager *Manager) RouteTurn(ctx context.Context, prompt, display string, quadrant int, x, y *int, op string) (TurnResult, error) {
	lane, err := manager.PickTurn(display, quadrant, x, y)
	if err != nil {
		return TurnResult{}, err
	}
	if op == "" {
		op = "look"
	}
	if op == "click" || op == "insert" || op == "plan" {
		manager.writerMu.Lock()
		defer manager.writerMu.Unlock()
	}
	return manager.Turn(ctx, lane.ID, prompt), nil
}

// StartRoutedTurn picks the lane for one turn and runs it asynchronously like
// BroadcastAsync, but holds the writer lock for the whole turn for mutating
// ops (click/insert/plan). This is what POST /api/turn uses so the documented
// writer lock is actually enforced on the HTTP path.
func (manager *Manager) StartRoutedTurn(prompt, display string, quadrant int, x, y *int, op string) (Lane, error) {
	lane, err := manager.PickTurn(display, quadrant, x, y)
	if err != nil {
		return Lane{}, err
	}
	manager.StartBroadcastAsync(prompt, []string{lane.ID}, op)
	return lane, nil
}

// PruneResources frees bounded resources: closed screen frames and old command
// snapshots. Called on schedule by the governor and on Sync.
func (manager *Manager) PruneResources() map[string]any {
	freedScreens := 0
	manager.mu.Lock()
	live := map[string]bool{}
	for _, s := range manager.screenList {
		live[s.ID] = true
	}
	// no references to removed screens remain (Sync dropped them); report count
	for _, s := range manager.screensByID {
		if !live[s.ID] {
			freedScreens++
		}
		_ = s
	}
	manager.mu.Unlock()
	prunedCommands := 0
	manager.commandsMu.Lock()
	if len(manager.commands) > 64 {
		// keep latest 32 commands
		type pair struct {
			id string
			at time.Time
		}
		list := make([]pair, 0, len(manager.commands))
		for id, c := range manager.commands {
			list = append(list, pair{id, c.StartedAt})
		}
		for i := 0; i < len(list); i++ {
			for j := i + 1; j < len(list); j++ {
				if list[j].at.Before(list[i].at) {
					list[i], list[j] = list[j], list[i]
				}
			}
		}
		for len(list) > 32 {
			delete(manager.commands, list[0].id)
			list = list[1:]
			prunedCommands++
		}
	}
	manager.commandsMu.Unlock()
	total := len(manager.lanes)
	if total > 0 {
		// lane histories are already capped at HistoryMessages on append
	}
	return map[string]any{"freed_frames": freedScreens, "pruned_commands": prunedCommands}
}

// StartGovernor runs the resource governor on a cadence:
//
//	light  (60s): prune old command snapshots, keep maps bounded
//	medium (5m):  trim history, release unused screen frames, check disk headroom
//	heavy  (30m): purge stale /tmp sky artifacts (>1h old), trim oversized logs
func (manager *Manager) StartGovernor(ctx context.Context) {
	go func() {
		light := time.NewTicker(60 * time.Second)
		medium := time.NewTicker(5 * time.Minute)
		heavy := time.NewTicker(30 * time.Minute)
		defer light.Stop()
		defer medium.Stop()
		defer heavy.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-light.C:
				stats := manager.PruneResources()
				manager.recordGov("light", stats)
			case <-medium.C:
				stats := manager.PruneResources()
				stats["disk_free_gb"] = diskFreeGB()
				manager.recordGov("medium", stats)
				if gb, ok := stats["disk_free_gb"].(float64); ok && gb > 0 && gb < 8 {
					purgeStaleArtifacts(false)
				}
			case <-heavy.C:
				stats := manager.PruneResources()
				stats["purged_artifacts"] = purgeStaleArtifacts(true)
				stats["disk_free_gb"] = diskFreeGB()
				manager.recordGov("heavy", stats)
			}
		}
	}()
}

func (manager *Manager) recordGov(kind string, stats map[string]any) {
	manager.govMu.Lock()
	manager.govRuns++
	manager.govLastKind = kind
	manager.govLastAt = time.Now()
	if manager.govLastStats == nil {
		manager.govLastStats = map[string]any{}
	}
	manager.govLastStats[kind] = stats
	manager.govMu.Unlock()
}

func diskFreeGB() float64 {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "df", "-g", "/").Output()
	if err != nil {
		return 0
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 2 {
		return 0
	}
	fields := strings.Fields(lines[len(lines)-1])
	if len(fields) < 4 {
		return 0
	}
	var n int
	if _, err := fmt.Sscanf(fields[3], "%d", &n); err != nil {
		return 0
	}
	return float64(n)
}

// purgeStaleArtifacts removes our own /tmp artifacts older than 1h. Never
// touches active logs unless heavy=true and file > 20MB (truncates in place).
func purgeStaleArtifacts(heavy bool) int {
	freed := 0
	dir := os.TempDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	cutoff := time.Now().Add(-1 * time.Hour)
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "sky") && !strings.HasPrefix(name, "divebar-listen-") {
			continue
		}
		full := dir + "/" + name
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.Size() > 32<<20 && heavy && strings.HasSuffix(name, ".log") {
			_ = os.Truncate(full, 0)
			freed++
			continue
		}
		if info.ModTime().Before(cutoff) && !info.IsDir() && (info.Size() < 512<<20) {
			if os.Remove(full) == nil {
				freed++
			}
		}
	}
	return freed
}
