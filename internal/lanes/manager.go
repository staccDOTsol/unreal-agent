package lanes

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/unreallabsai/unreal-agent/internal/remotes"
)

const (
	// HistoryMessages caps per-lane conversation memory. Screen frames from
	// previous turns are not resent, so history stays cheap.
	HistoryMessages     = 16
	DefaultQuadrants    = 4
	DefaultSystemPrompt = "You are one quadrant-lane of a multi-screen computer-use agent. You only see your quadrant of the screen. Reply with the single next concrete action or the result. Be terse."
)

// Rect is a region of a screen, in points.
type Rect struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// Screen is a physical display or a virtual display fed over the API.
type Screen struct {
	ID          string    `json:"id"`
	Kind        string    `json:"kind"` // display | virtual
	Name        string    `json:"name"`
	DisplayID   uint32    `json:"display_id,omitempty"`
	X           int       `json:"x"` // global point origin for physical displays
	Y           int       `json:"y"`
	Width       int       `json:"width"`
	Height      int       `json:"height"`
	PixelWidth  int       `json:"pixel_width"`
	PixelHeight int       `json:"pixel_height"`
	Main        bool      `json:"main"`
	Online      bool      `json:"online"`
	RemoteHost  string    `json:"remote_host,omitempty"`
	HasFrame    bool      `json:"has_frame"`
	UpdatedAt   time.Time `json:"updated_at"`

	mu    *sync.RWMutex
	frame []byte
}

// Usage is token accounting for a lane.
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

// Lane is one quadrant of one screen, with its own memory and model.
type Lane struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	ScreenID  string    `json:"screen_id"`
	Quadrant  int       `json:"quadrant"` // 0 TL, 1 TR, 2 BL, 3 BR
	Rect      Rect      `json:"rect"`
	Model     string    `json:"model"`
	Status    string    `json:"status"` // idle | busy | error
	Reply     string    `json:"reply"`
	Error     string    `json:"error"`
	Turns     int       `json:"turns"`
	Usage     Usage     `json:"usage"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	mu      *sync.Mutex
	history []chatMessage
}

// Manager owns all screens, lanes, and the shared gateway connection.
type Manager struct {
	screens      Screens
	gatewayURL   string
	client       *http.Client
	systemPrompt string
	whisperModel string
	home         string

	commandsMu    sync.Mutex
	commands      map[string]*Command
	latestCommand string

	windowID     string
	writerMu     sync.Mutex
	pointerMu    sync.Mutex
	pointerX     int
	pointerY     int
	pointerAt    time.Time
	pointerOK    bool
	govMu        sync.Mutex
	govRuns      int
	govLastKind  string
	govLastAt    time.Time
	govLastStats map[string]any

	mu           sync.RWMutex
	quadrants    int
	virtualCount int
	remotes      []RemoteScreen
	screenList   []*Screen
	screensByID  map[string]*Screen
	lanes        map[string]*Lane
	order        []string
}

// RemoteScreen describes a screen on another SSH-reachable machine.
type RemoteScreen struct {
	Name   string
	Target string
	Width  int
	Height int
}

// Options configures a Manager.
type Options struct {
	Screens         Screens
	GatewayURL      string
	Client          *http.Client
	SystemPrompt    string
	WhisperModel    string
	Home            string
	VirtualDisplays int
	Quadrants       int
	RemoteScreens   []RemoteScreen
}

// NewManager builds a lane manager. Quadrants defaults to 4 (2x2 per screen).
func NewManager(options Options) *Manager {
	screens := options.Screens
	if screens == nil {
		screens = SystemScreens()
	}
	client := options.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	gatewayURL := strings.TrimRight(strings.TrimSpace(options.GatewayURL), "/")
	if gatewayURL == "" {
		gatewayURL = "http://127.0.0.1:8484/v1"
	}
	systemPrompt := strings.TrimSpace(options.SystemPrompt)
	if systemPrompt == "" {
		systemPrompt = DefaultSystemPrompt
	}
	quadrants := options.Quadrants
	if quadrants == 0 {
		quadrants = DefaultQuadrants
	}
	manager := &Manager{
		screens: screens, gatewayURL: gatewayURL, client: client,
		systemPrompt: systemPrompt, whisperModel: strings.TrimSpace(options.WhisperModel),
		quadrants: quadrants, home: options.Home,
		virtualCount: options.VirtualDisplays, screensByID: map[string]*Screen{},
		lanes: map[string]*Lane{}, remotes: options.RemoteScreens,
		windowID: fmt.Sprintf("window-%d-%d", os.Getpid(), time.Now().Unix()),
	}
	manager.Sync()
	return manager
}

// quadrantRects splits a screen into count row-major tiles. The common cases
// keep the classic 2x2 (4) and 1x2 (2) layouts exactly; other counts use the
// smallest near-square grid so config quadrants up to 16 are real lanes.
func quadrantRects(width, height, count int) []Rect {
	if count <= 0 {
		count = DefaultQuadrants
	}
	cols := int(math.Ceil(math.Sqrt(float64(count))))
	rows := (count + cols - 1) / cols
	rects := make([]Rect, 0, count)
	for i := 0; i < count; i++ {
		col, row := i%cols, i/cols
		x0 := width * col / cols
		x1 := width * (col + 1) / cols
		y0 := height * row / rows
		y1 := height * (row + 1) / rows
		rects = append(rects, Rect{X: x0, Y: y0, Width: x1 - x0, Height: y1 - y0})
	}
	return rects
}

// Sync reconciles the lane table with the current physical displays, the
// configured virtual display count, and the quadrant count.
func (manager *Manager) Sync() []Screen {
	displays, _ := manager.screens.Displays()
	manager.mu.Lock()
	defer manager.mu.Unlock()

	nextScreens := make([]*Screen, 0, len(displays)+manager.virtualCount)
	nextByID := map[string]*Screen{}
	for _, display := range displays {
		id := fmt.Sprintf("display-%d", display.ID)
		screen := manager.screensByID[id]
		if screen == nil {
			screen = &Screen{ID: id, Kind: "display", mu: &sync.RWMutex{}}
		}
		screen.Kind = "display"
		screen.Name = display.Name
		screen.DisplayID = display.ID
		screen.X, screen.Y = display.X, display.Y
		screen.Width, screen.Height = display.Width, display.Height
		screen.PixelWidth, screen.PixelHeight = display.PixelWidth, display.PixelHeight
		if len(screen.frame) > 0 && screen.UpdatedAt.After(time.Now().Add(-45*time.Second)) {
			// keep pixel dimensions of a recently pushed video frame (e.g. 1600-wide decoder output)
			if cfg, derr := png.DecodeConfig(bytes.NewReader(screen.frame)); derr == nil && cfg.Width > 0 && cfg.Height > 0 {
				screen.PixelWidth, screen.PixelHeight = cfg.Width, cfg.Height
			}
		}
		screen.Main = display.Main
		screen.Online = display.Online
		nextScreens = append(nextScreens, screen)
		nextByID[id] = screen
	}
	for _, remote := range manager.remotes {
		name := strings.TrimSpace(remote.Name)
		if name == "" {
			continue
		}
		id := fmt.Sprintf("remote-%s", name)
		screen := manager.screensByID[id]
		if screen == nil {
			screen = &Screen{ID: id, Kind: "remote", mu: &sync.RWMutex{}}
		}
		width, height := remote.Width, remote.Height
		if width <= 0 || height <= 0 {
			width, height = 1728, 1117
		}
		screen.Kind = "remote"
		screen.Name = "Remote " + name
		screen.RemoteHost = remote.Target
		screen.Width, screen.Height = width, height
		screen.PixelWidth, screen.PixelHeight = width, height
		screen.Main = false
		screen.Online = true
		nextScreens = append(nextScreens, screen)
		nextByID[id] = screen
	}
	for i := 0; i < manager.virtualCount; i++ {
		id := fmt.Sprintf("virtual-%d", i+1)
		screen := manager.screensByID[id]
		if screen == nil {
			screen = &Screen{ID: id, Kind: "virtual", Name: fmt.Sprintf("Virtual %d", i+1), Width: 1280, Height: 800, Online: true, mu: &sync.RWMutex{}}
		}
		screen.Kind = "virtual"
		screen.Online = true
		nextScreens = append(nextScreens, screen)
		nextByID[id] = screen
	}
	for id, old := range manager.screensByID {
		if _, keep := nextByID[id]; !keep && old != nil {
			old.mu.Lock()
			old.frame = nil
			old.mu.Unlock()
		}
	}
	manager.screenList = nextScreens
	manager.screensByID = nextByID

	order := make([]string, 0, len(nextScreens)*manager.quadrants)
	nextLanes := map[string]*Lane{}
	for _, screen := range nextScreens {
		rects := quadrantRects(screen.Width, screen.Height, manager.quadrants)
		labels := []string{"TL", "TR", "BL", "BR"}
		for q := 0; q < manager.quadrants && q < len(rects); q++ {
			id := fmt.Sprintf("%s-q%d", screen.ID, q)
			lane := manager.lanes[id]
			if lane == nil {
				now := time.Now()
				label := fmt.Sprintf("%s Q%d", screen.Name, q)
				if q < len(labels) {
					label = fmt.Sprintf("%s %s", screen.Name, labels[q])
				}
				lane = &Lane{ID: id, Name: label, ScreenID: screen.ID, Quadrant: q, Status: "idle", CreatedAt: now, UpdatedAt: now, mu: &sync.Mutex{}}
			}
			lane.Rect = rects[q]
			nextLanes[id] = lane
			order = append(order, id)
		}
	}
	manager.lanes = nextLanes
	manager.order = order
	return append([]Screen(nil), manager.screenSnapshots()...)
}

func (manager *Manager) screenSnapshots() []Screen {
	out := make([]Screen, 0, len(manager.screenList))
	for _, screen := range manager.screenList {
		out = append(out, screen.snapshot())
	}
	return out
}

func (screen *Screen) snapshot() Screen {
	screen.mu.RLock()
	defer screen.mu.RUnlock()
	clone := *screen
	clone.HasFrame = len(screen.frame) > 0
	clone.frame = nil
	return clone
}

// SetVirtualDisplays changes the number of virtual displays and rescans.
func (manager *Manager) SetVirtualDisplays(count int) []Screen {
	if count < 0 {
		count = 0
	}
	manager.mu.Lock()
	manager.virtualCount = count
	manager.mu.Unlock()
	return manager.Sync()
}

// VirtualDisplays returns the configured virtual display count.
func (manager *Manager) VirtualDisplays() int {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return manager.virtualCount
}

// Quadrants returns the lane count per screen.
func (manager *Manager) Quadrants() int { return manager.quadrants }

// Screens returns snapshots of all screens.
func (manager *Manager) Screens() []Screen {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return manager.screenSnapshots()
}

// ScreensByID returns a snapshot of one screen.
func (manager *Manager) Screen(id string) (Screen, bool) {
	manager.mu.RLock()
	screen, ok := manager.screensByID[id]
	manager.mu.RUnlock()
	if !ok {
		return Screen{}, false
	}
	return screen.snapshot(), true
}

// PushScreenFrame stores a full-screen PNG for any screen (virtual, physical
// or remote). Quadrant lanes slice it automatically: virtual screens adopt the
// PNG dimensions, while physical/remote screens keep their point dimensions
// and use the PNG as the pixel source (useful when OS screen capture lacks TCC
// and frames come from the hijacked Skydive video stream instead).
func (manager *Manager) PushScreenFrame(screenID string, frame []byte) error {
	if len(frame) == 0 {
		return errors.New("empty frame")
	}
	manager.mu.RLock()
	screen, ok := manager.screensByID[screenID]
	manager.mu.RUnlock()
	if !ok {
		return fmt.Errorf("screen %s not found", screenID)
	}
	config, err := png.DecodeConfig(bytes.NewReader(frame))
	if err != nil {
		return fmt.Errorf("frame must be PNG: %w", err)
	}
	screen.mu.Lock()
	screen.frame = append([]byte(nil), frame...)
	screen.PixelWidth, screen.PixelHeight = config.Width, config.Height
	if screen.Kind == "virtual" {
		screen.Width, screen.Height = config.Width, config.Height
	}
	screen.UpdatedAt = time.Now()
	screen.mu.Unlock()
	if screen.Kind == "virtual" {
		manager.Sync()
	}
	return nil
}

// Lane returns a snapshot of one lane.
func (manager *Manager) Lane(id string) (Lane, error) {
	manager.mu.RLock()
	lane, ok := manager.lanes[id]
	manager.mu.RUnlock()
	if !ok {
		return Lane{}, ErrLaneNotFound
	}
	return lane.snapshot(), nil
}

// ErrLaneNotFound is returned for unknown lane ids.
var ErrLaneNotFound = errors.New("lane not found")

func (lane *Lane) snapshot() Lane {
	lane.mu.Lock()
	defer lane.mu.Unlock()
	return Lane{
		ID: lane.ID, Name: lane.Name, ScreenID: lane.ScreenID, Quadrant: lane.Quadrant, Rect: lane.Rect,
		Model: lane.Model, Status: lane.Status, Reply: lane.Reply, Error: lane.Error, Turns: lane.Turns,
		Usage: lane.Usage, CreatedAt: lane.CreatedAt, UpdatedAt: lane.UpdatedAt,
	}
}

// Lanes returns snapshots in screen→quadrant order.
func (manager *Manager) Lanes() []Lane {
	manager.mu.RLock()
	ids := append([]string(nil), manager.order...)
	manager.mu.RUnlock()
	out := make([]Lane, 0, len(ids))
	for _, id := range ids {
		if lane, err := manager.Lane(id); err == nil {
			out = append(out, lane)
		}
	}
	return out
}

// State is the full status payload for the API and dashboard.
type State struct {
	WindowID        string         `json:"window_id"`
	Topology        *Topology      `json:"topology,omitempty"`
	Gov             map[string]any `json:"gov,omitempty"`
	Gateway         string         `json:"gateway"`
	Capture         bool           `json:"capture"`
	Quadrants       int            `json:"quadrants"`
	VirtualDisplays int            `json:"virtual_displays"`
	Screens         []Screen       `json:"screens"`
	Lanes           []Lane         `json:"lanes"`
	Busy            int            `json:"busy"`
	Command         *Command       `json:"command,omitempty"`
	UpdatedAt       time.Time      `json:"updated_at"`
}

// State returns the whole screen+lane picture.
func (manager *Manager) State() State {
	screens := manager.Screens()
	lanes := manager.Lanes()
	busy := 0
	for _, lane := range lanes {
		if lane.Status == "busy" {
			busy++
		}
	}
	topo := manager.Topology()
	manager.govMu.Lock()
	gov := map[string]any{"runs": manager.govRuns, "last_kind": manager.govLastKind, "last_at": manager.govLastAt, "stats": manager.govLastStats}
	manager.govMu.Unlock()
	return State{
		WindowID: manager.windowID, Topology: &topo, Gov: gov,
		Gateway: manager.gatewayURL, Capture: manager.screens.Permission(),
		Quadrants: manager.quadrants, VirtualDisplays: manager.virtualCount,
		Screens: screens, Lanes: lanes, Busy: busy, Command: manager.LatestCommand(), UpdatedAt: time.Now(),
	}
}

// TurnResult is the outcome of one lane turn.
type TurnResult struct {
	LaneID string `json:"lane_id"`
	Reply  string `json:"reply,omitempty"`
	Error  string `json:"error,omitempty"`
	Usage  Usage  `json:"usage"`
	Millis int64  `json:"millis"`
}

// Turn captures the lane's quadrant, asks the gateway, and stores the reply.
func (manager *Manager) Turn(ctx context.Context, id, prompt string) TurnResult {
	started := time.Now()
	result := TurnResult{LaneID: id}
	manager.mu.RLock()
	lane, ok := manager.lanes[id]
	manager.mu.RUnlock()
	if !ok {
		result.Error = ErrLaneNotFound.Error()
		result.Millis = time.Since(started).Milliseconds()
		return result
	}
	reply, usage, err := manager.runTurn(ctx, lane, strings.TrimSpace(prompt))
	result.Millis = time.Since(started).Milliseconds()
	if err != nil {
		result.Error = err.Error()
		return result
	}
	result.Reply = reply
	result.Usage = usage
	return result
}

func (manager *Manager) runTurn(ctx context.Context, lane *Lane, prompt string) (string, Usage, error) {
	lane.mu.Lock()
	defer lane.mu.Unlock()
	if prompt == "" {
		prompt = "What is in your quadrant? Reply in one short sentence."
	}
	frame, err := manager.frameFor(lane)
	if err != nil {
		lane.Status = "error"
		lane.Error = err.Error()
		lane.UpdatedAt = time.Now()
		return "", Usage{}, err
	}
	lane.Status = "busy"
	lane.Error = ""
	lane.UpdatedAt = time.Now()

	userContent := []map[string]any{
		{"type": "text", "text": prompt},
		{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(frame)}},
	}
	messages := []chatMessage{{Role: "system", Content: manager.systemPrompt}}
	messages = append(messages, lane.history...)
	messages = append(messages, chatMessage{Role: "user", Content: userContent})

	reply, usage, err := manager.callGateway(ctx, lane.Model, messages)
	if err != nil {
		lane.Status = "error"
		lane.Error = err.Error()
		lane.UpdatedAt = time.Now()
		return "", Usage{}, err
	}
	lane.history = append(lane.history,
		chatMessage{Role: "user", Content: prompt},
		chatMessage{Role: "assistant", Content: reply},
	)
	if len(lane.history) > HistoryMessages {
		lane.history = lane.history[len(lane.history)-HistoryMessages:]
	}
	lane.Reply = reply
	lane.Status = "idle"
	lane.Turns++
	lane.Usage.InputTokens += usage.InputTokens
	lane.Usage.OutputTokens += usage.OutputTokens
	lane.Usage.TotalTokens += usage.TotalTokens
	lane.UpdatedAt = time.Now()
	return reply, usage, nil
}

// frameFor returns the PNG for a lane's quadrant. Callers hold lane.mu.
func (manager *Manager) frameFor(lane *Lane) ([]byte, error) {
	manager.mu.RLock()
	screen, ok := manager.screensByID[lane.ScreenID]
	manager.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("screen %s not found", lane.ScreenID)
	}
	var full []byte
	var err error
	screen.mu.RLock()
	pushed := append([]byte(nil), screen.frame...)
	pushedFresh := len(pushed) > 0 && (screen.Kind == "virtual" || time.Since(screen.UpdatedAt) < 45*time.Second)
	screen.mu.RUnlock()
	if pushedFresh {
		full = pushed
	} else if screen.Kind == "virtual" {
		return nil, fmt.Errorf("virtual screen %s has no frame yet: POST /api/screens/%s/frame with image/png", screen.ID, screen.ID)
	} else if screen.Kind == "remote" {
		full, err = remotes.CaptureScreen(context.Background(), screen.RemoteHost)
		if err != nil {
			return nil, err
		}
	} else {
		full, err = manager.screens.Capture(screen.DisplayID)
		if err != nil {
			return nil, err
		}
	}
	return cropPNG(full, screen.snapshot(), lane.Rect)
}

// cropPNG cuts a point-based rectangle out of a full-screen PNG.
func cropPNG(fullPNG []byte, screen Screen, rect Rect) ([]byte, error) {
	img, err := png.Decode(bytes.NewReader(fullPNG))
	if err != nil {
		return nil, fmt.Errorf("decode screen: %w", err)
	}
	bounds := img.Bounds()
	scaleX, scaleY := 1.0, 1.0
	if screen.Width > 0 && screen.PixelWidth > 0 {
		scaleX = float64(screen.PixelWidth) / float64(screen.Width)
	}
	if screen.Height > 0 && screen.PixelHeight > 0 {
		scaleY = float64(screen.PixelHeight) / float64(screen.Height)
	}
	left := bounds.Min.X + int(float64(rect.X)*scaleX)
	top := bounds.Min.Y + int(float64(rect.Y)*scaleY)
	right := left + int(float64(rect.Width)*scaleX)
	bottom := top + int(float64(rect.Height)*scaleY)
	if rect.Width <= 0 || rect.Height <= 0 {
		left, top, right, bottom = bounds.Min.X, bounds.Min.Y, bounds.Max.X, bounds.Max.Y
	}
	if left < bounds.Min.X {
		left = bounds.Min.X
	}
	if top < bounds.Min.Y {
		top = bounds.Min.Y
	}
	if right > bounds.Max.X {
		right = bounds.Max.X
	}
	if bottom > bounds.Max.Y {
		bottom = bounds.Max.Y
	}
	if right-left < 1 || bottom-top < 1 {
		return nil, fmt.Errorf("rect %v is outside screen %s", rect, screen.ID)
	}
	type subImager interface {
		SubImage(r image.Rectangle) image.Image
	}
	sub, ok := img.(subImager)
	if !ok {
		return nil, errors.New("screen image cannot be cropped")
	}
	var out bytes.Buffer
	if err := png.Encode(&out, sub.SubImage(image.Rect(left, top, right, bottom))); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (manager *Manager) callGateway(ctx context.Context, model string, messages []chatMessage) (string, Usage, error) {
	payload := map[string]any{"messages": messages, "stream": false}
	if strings.TrimSpace(model) != "" {
		payload["model"] = model
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", Usage{}, err
	}
	url := manager.gatewayURL + "/chat/completions"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", Usage{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := manager.client.Do(request)
	if err != nil {
		return "", Usage{}, fmt.Errorf("gateway unreachable at %s: %w", manager.gatewayURL, err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 32<<20))
	if err != nil {
		return "", Usage{}, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", Usage{}, gatewayError(response.StatusCode, data)
	}
	var decoded struct {
		Choices []struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return "", Usage{}, fmt.Errorf("gateway returned invalid JSON: %w", err)
	}
	usage := Usage{InputTokens: decoded.Usage.PromptTokens, OutputTokens: decoded.Usage.CompletionTokens, TotalTokens: decoded.Usage.TotalTokens}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	}
	if len(decoded.Choices) == 0 {
		return "", usage, errors.New("gateway reply had no choices")
	}
	return contentText(decoded.Choices[0].Message.Content), usage, nil
}

func contentText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var builder strings.Builder
		for _, part := range parts {
			builder.WriteString(part.Text)
		}
		return builder.String()
	}
	return strings.TrimSpace(string(raw))
}

func gatewayError(status int, data []byte) error {
	var decoded struct {
		Error struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &decoded) == nil && decoded.Error.Message != "" {
		return fmt.Errorf("gateway %d: %s", status, decoded.Error.Message)
	}
	message := strings.TrimSpace(string(data))
	if len(message) > 300 {
		message = message[:300]
	}
	return fmt.Errorf("gateway %d: %s", status, message)
}

// Broadcast sends one prompt to lanes in parallel. An empty lane list or the
// single entry "all" targets every lane.
func (manager *Manager) Broadcast(ctx context.Context, prompt string, laneIDs []string) []TurnResult {
	if len(laneIDs) == 0 || (len(laneIDs) == 1 && laneIDs[0] == "all") {
		lanes := manager.Lanes()
		laneIDs = laneIDs[:0]
		for _, lane := range lanes {
			laneIDs = append(laneIDs, lane.ID)
		}
	}
	results := make([]TurnResult, len(laneIDs))
	var wait sync.WaitGroup
	for i, id := range laneIDs {
		wait.Add(1)
		go func(index int, laneID string) {
			defer wait.Done()
			results[index] = manager.Turn(ctx, laneID, prompt)
		}(i, id)
	}
	wait.Wait()
	sort.SliceStable(results, func(i, j int) bool { return results[i].LaneID < results[j].LaneID })
	return results
}

// BroadcastAsync starts a broadcast in the background and returns the number
// of lanes it will run.
func (manager *Manager) BroadcastAsync(prompt string, laneIDs []string) int {
	return manager.StartBroadcastAsync(prompt, laneIDs, "look")
}

// StartBroadcastAsync runs a prompt on the given lanes ("all"/empty = every
// lane) asynchronously. Mutating ops (click/insert/plan) hold the writer lock
// for the whole broadcast so explicit lane lists cannot bypass the lock.
func (manager *Manager) StartBroadcastAsync(prompt string, laneIDs []string, op string) int {
	if len(laneIDs) == 0 || (len(laneIDs) == 1 && laneIDs[0] == "all") {
		laneIDs = nil
		for _, lane := range manager.Lanes() {
			laneIDs = append(laneIDs, lane.ID)
		}
	}
	ids := append([]string(nil), laneIDs...)
	mutating := op == "click" || op == "insert" || op == "plan"
	go func() {
		if mutating {
			manager.writerMu.Lock()
			defer manager.writerMu.Unlock()
		}
		manager.Broadcast(context.Background(), prompt, ids)
	}()
	return len(ids)
}
