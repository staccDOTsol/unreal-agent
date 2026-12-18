package lanes

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeScreens struct {
	displays []Display
	frame    []byte
	perm     bool
}

func (f fakeScreens) Displays() ([]Display, error) { return f.displays, nil }
func (f fakeScreens) Capture(uint32) ([]byte, error) {
	if len(f.frame) == 0 {
		return nil, ErrNoScreen
	}
	return f.frame, nil
}
func (f fakeScreens) Permission() bool { return f.perm }

func makePNG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func testDisplays() []Display {
	return []Display{{ID: 1, Name: "Display 1", Width: 1000, Height: 500, PixelWidth: 1000, PixelHeight: 500, Main: true, Online: true}}
}

func newTestManager(t *testing.T, quadrants, virtual int, gateway string) *Manager {
	t.Helper()
	return NewManager(Options{
		Home:            t.TempDir(),
		Screens:         fakeScreens{displays: testDisplays(), frame: makePNG(t, 1000, 500), perm: true},
		GatewayURL:      gateway,
		Quadrants:       quadrants,
		VirtualDisplays: virtual,
		RemoteScreens:   []RemoteScreen{{Name: "mac1", Target: "mac1", Width: 800, Height: 600}},
	})
}

func TestQuadrantRectsGrid(t *testing.T) {
	rects := quadrantRects(1000, 500, 4)
	want := []Rect{{0, 0, 500, 250}, {500, 0, 500, 250}, {0, 250, 500, 250}, {500, 250, 500, 250}}
	if len(rects) != len(want) {
		t.Fatalf("4 quadrants = %v", rects)
	}
	for i := range want {
		if rects[i] != want[i] {
			t.Fatalf("rect %d = %+v, want %+v", i, rects[i], want[i])
		}
	}
	if got := quadrantRects(1000, 500, 2); len(got) != 2 || got[0] != (Rect{0, 0, 500, 500}) || got[1] != (Rect{500, 0, 500, 500}) {
		t.Fatalf("2 quadrants = %v", got)
	}
	if got := quadrantRects(1000, 500, 1); len(got) != 1 || got[0] != (Rect{0, 0, 1000, 500}) {
		t.Fatalf("1 quadrant = %v", got)
	}
	if got := quadrantRects(900, 600, 8); len(got) != 8 {
		t.Fatalf("8 quadrants = %d rects", len(got))
	}
}

func TestQuadrantFor(t *testing.T) {
	screen := Screen{Width: 1000, Height: 500}
	cases := []struct{ x, y, q, want int }{
		{10, 10, 4, 0}, {900, 10, 4, 1}, {10, 400, 4, 2}, {900, 400, 4, 3},
		{10, 10, 8, 0}, {350, 10, 8, 1}, {700, 10, 8, 2}, {10, 300, 8, 3},
	}
	for _, c := range cases {
		if got := quadrantFor(screen, c.x, c.y, c.q); got != c.want {
			t.Errorf("quadrantFor(%d,%d,q=%d) = %d, want %d", c.x, c.y, c.q, got, c.want)
		}
	}
}

func TestTopologyLanesPerPhysicalVirtualAndRemoteDisplay(t *testing.T) {
	m := newTestManager(t, 4, 1, "http://127.0.0.1:1/v1")
	screens := m.Screens()
	if len(screens) != 3 {
		t.Fatalf("screens = %d, want 3 (physical + remote + virtual)", len(screens))
	}
	lanes := m.Lanes()
	if len(lanes) != 12 {
		t.Fatalf("lanes = %d, want 12 (3 displays x 4 quadrants)", len(lanes))
	}
	byID := map[string]Lane{}
	for _, l := range lanes {
		byID[l.ID] = l
	}
	for _, id := range []string{"display-1-q0", "display-1-q3", "remote-mac1-q0", "remote-mac1-q3", "virtual-1-q0", "virtual-1-q3"} {
		if _, ok := byID[id]; !ok {
			t.Fatalf("missing lane %s (got %v)", id, lanes)
		}
	}
	if byID["display-1-q0"].Rect != (Rect{0, 0, 500, 250}) || byID["display-1-q3"].Rect != (Rect{500, 250, 500, 250}) {
		t.Fatalf("display quadrant rects: %+v %+v", byID["display-1-q0"].Rect, byID["display-1-q3"].Rect)
	}
	topo := m.Topology()
	if topo.Lanes != 12 || len(topo.Displays) != 3 {
		t.Fatalf("topology lanes=%d displays=%d", topo.Lanes, len(topo.Displays))
	}
	if topo.WindowID == "" {
		t.Fatal("missing window id")
	}
}

func TestVirtualDisplayFramePushAndCrop(t *testing.T) {
	m := newTestManager(t, 4, 1, "http://127.0.0.1:1/v1")
	if err := m.PushScreenFrame("display-1", makePNG(t, 1000, 500)); err != nil {
		t.Fatalf("push physical display frame: %v", err)
	}
	if scr, ok := m.Screen("display-1"); !ok || !scr.HasFrame {
		t.Fatalf("physical display should keep pushed frame: %+v", scr)
	}
	if err := m.PushScreenFrame("virtual-1", []byte("not a png")); err == nil {
		t.Fatal("expected bad png rejection")
	}
	if err := m.PushScreenFrame("virtual-1", makePNG(t, 640, 320)); err != nil {
		t.Fatalf("push virtual frame: %v", err)
	}
	lanes := m.Lanes()
	var virtualLane *Lane
	for i := range lanes {
		if lanes[i].ID == "virtual-1-q0" {
			virtualLane = &lanes[i]
			break
		}
	}
	if virtualLane == nil {
		t.Fatal("missing virtual-1-q0")
	}
	if virtualLane.Rect != (Rect{0, 0, 320, 160}) {
		t.Fatalf("virtual q0 rect after frame = %+v", virtualLane.Rect)
	}
	screen, _ := m.Screen("virtual-1")
	if !screen.HasFrame || screen.Width != 640 || screen.Height != 320 {
		t.Fatalf("virtual screen = %+v", screen)
	}
	if _, err := m.frameFor(virtualLane); err != nil {
		t.Fatalf("frameFor virtual lane: %v", err)
	}
}

func TestPickTurnAndPickWindow(t *testing.T) {
	m := newTestManager(t, 4, 1, "http://127.0.0.1:1/v1")
	lane, err := m.PickTurn("display-1", 3, nil, nil)
	if err != nil || lane.ID != "display-1-q3" {
		t.Fatalf("explicit quadrant: %v %v", lane.ID, err)
	}
	x, y := 750, 10
	lane, err = m.PickTurn("", 0, &x, &y)
	if err != nil || lane.ID != "display-1-q1" {
		t.Fatalf("point pick: %v %v", lane.ID, err)
	}
	lane, err = m.PickTurn("mac1", 2, nil, nil)
	if err != nil || lane.ID != "remote-mac1-q2" {
		t.Fatalf("remote display pick: %v %v", lane.ID, err)
	}
	// pointer outside every display falls back to main display Q0
	m.pointerOK, m.pointerX, m.pointerY, m.pointerAt = true, -1, -1, time.Now()
	lane, err = m.PickTurn("", 0, nil, nil)
	if err != nil || lane.ID != "display-1-q0" {
		t.Fatalf("fallback pick: %v %v", lane.ID, err)
	}
	// unused boundary check: invalid explicit quadrant clamps to Q0
	lane, err = m.PickTurn("display-1", 99, nil, nil)
	if err != nil || lane.ID != "display-1-q0" {
		t.Fatalf("invalid quadrant clamp: %v %v", lane.ID, err)
	}

	script := filepath.Join(t.TempDir(), "skywindows")
	body := `{"windows":[{"id":7,"app":"Terminal","title":"shell","x":600,"y":100,"w":100,"h":100}]}`
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat <<'EOF'\n"+body+"\nEOF\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SKY_WINDOWS_BIN", script)
	wp := m.WindowPlacements(m.Screens())
	if len(wp) != 1 || wp[0].Quadrant != 1 || wp[0].LaneID != "display-1-q1" || wp[0].Display != "display-1" {
		t.Fatalf("window placements = %+v", wp)
	}
	lane, placed, err := m.PickWindow("terminal")
	if err != nil || lane.ID != "display-1-q1" || placed.App != "Terminal" {
		t.Fatalf("PickWindow = %v %+v %v", lane.ID, placed, err)
	}
}

func TestLanesServerTopologyPickAndVirtual(t *testing.T) {
	m := newTestManager(t, 4, 1, "http://127.0.0.1:1/v1")
	ts := httptest.NewServer(NewServer(m))
	defer ts.Close()

	get := func(path string) (int, map[string]any) {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return resp.StatusCode, body
	}
	post := func(path, payload string) (int, map[string]any) {
		resp, err := http.Post(ts.URL+path, "application/json", strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		var body map[string]any
		_ = json.Unmarshal(data, &body)
		return resp.StatusCode, body
	}

	code, topo := get("/api/topology")
	if code != 200 || topo["lanes"].(float64) != 12 {
		t.Fatalf("topology %d %v", code, topo)
	}
	code, pick := post("/api/pick", `{"x":750,"y":10}`)
	if code != 200 || pick["lane_id"] != "display-1-q1" {
		t.Fatalf("pick %d %v", code, pick)
	}
	code, vd := post("/api/virtual-displays", `{"count":2}`)
	if code != 200 || vd["lanes"].(float64) != 16 {
		t.Fatalf("virtual displays %d %v", code, vd)
	}
	// frame push for the new virtual display
	frame := makePNG(t, 320, 200)
	resp, err := http.Post(ts.URL+"/api/screens/virtual-2/frame", "image/png", bytes.NewReader(frame))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("frame push status = %d", resp.StatusCode)
	}
}

func TestStartRoutedTurnHoldsWriterLockForMutatingOps(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-release
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": "ok"}}},
		})
	}))
	defer gateway.Close()
	m := newTestManager(t, 4, 1, gateway.URL+"/v1")
	lane, err := m.StartRoutedTurn("click it", "display-1", 0, nil, nil, "plan")
	if err != nil || lane.ID != "display-1-q0" {
		t.Fatalf("start routed turn: %v %v", lane.ID, err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("turn never reached gateway")
	}
	if m.writerMu.TryLock() {
		m.writerMu.Unlock()
		t.Fatal("writer lock was not held during mutating plan turn")
	}
	close(release)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if m.writerMu.TryLock() {
			m.writerMu.Unlock()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("writer lock was not released after turn finished")
}

func TestStartRoutedTurnLookDoesNotLockWriter(t *testing.T) {
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": "looked"}}},
		})
	}))
	defer gateway.Close()
	m := newTestManager(t, 4, 1, gateway.URL+"/v1")
	if _, err := m.StartRoutedTurn("describe", "display-1", 0, nil, nil, "look"); err != nil {
		t.Fatalf("look turn: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		lanes := m.Lanes()
		for _, l := range lanes {
			if l.ID == "display-1-q0" && l.Status == "idle" && l.Reply == "looked" {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("look turn did not complete")
}

func TestMultiDisplayGlobalCoordinates(t *testing.T) {
	displays := []Display{
		{ID: 1, Name: "Main", X: 0, Y: 0, Width: 1000, Height: 500, PixelWidth: 1000, PixelHeight: 500, Main: true, Online: true},
		{ID: 2, Name: "Side", X: 1000, Y: 0, Width: 800, Height: 600, PixelWidth: 800, PixelHeight: 600, Online: true},
	}
	m := NewManager(Options{
		Home: t.TempDir(), Screens: fakeScreens{displays: displays, frame: makePNG(t, 10, 10), perm: true},
		GatewayURL: "http://127.0.0.1:1/v1", Quadrants: 4,
	})
	if len(m.Lanes()) != 8 {
		t.Fatalf("lanes = %d, want 8 (2 physical displays x 4 quadrants)", len(m.Lanes()))
	}
	x, y := 1500, 100
	lane, err := m.PickTurn("", 0, &x, &y)
	if err != nil || lane.ID != "display-2-q1" {
		t.Fatalf("secondary display point pick = %v %v", lane.ID, err)
	}
	script := filepath.Join(t.TempDir(), "skywindows")
	body := `{"windows":[{"id":9,"app":"Xcode","title":"side","x":1100,"y":250,"w":100,"h":100}]}`
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat <<'EOF'\n"+body+"\nEOF\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SKY_WINDOWS_BIN", script)
	wp := m.WindowPlacements(m.Screens())
	if len(wp) != 1 || wp[0].Display != "display-2" || wp[0].Quadrant != 2 || wp[0].LaneID != "display-2-q2" {
		t.Fatalf("secondary display window placement = %+v", wp)
	}
}

func TestParseAssignmentsFiltersUnknownLanes(t *testing.T) {
	lanes := []Lane{{ID: "display-1-q0"}, {ID: "display-1-q1"}}
	reply := `{"assignments":[{"lane_id":"display-1-q0","instruction":"look"},{"lane":"display-1-q1","instruction":"draw"},{"lane_id":"nope","instruction":"x"},{"lane_id":"display-1-q0","instruction":" "}]}`
	got := parseAssignments(reply, lanes)
	if len(got) != 2 || got[0].LaneID != "display-1-q0" || got[1].LaneID != "display-1-q1" {
		t.Fatalf("assignments = %+v", got)
	}
}

func TestResolveWhisperModelOrder(t *testing.T) {
	home := t.TempDir()
	models := filepath.Join(home, "fullstacc-factory", "models")
	if err := os.MkdirAll(models, 0o755); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(models, "ggml-large-v3-turbo-q5_0.bin")
	small := filepath.Join(models, "ggml-small.en.bin")
	_ = os.WriteFile(large, []byte("x"), 0o600)
	_ = os.WriteFile(small, []byte("x"), 0o600)
	if got := resolveWhisperModel("", home); got != large {
		t.Fatalf("resolveWhisperModel default = %q, want large", got)
	}
	custom := filepath.Join(home, "custom.bin")
	_ = os.WriteFile(custom, []byte("x"), 0o600)
	if got := resolveWhisperModel("~/custom.bin", home); got != custom {
		t.Fatalf("resolveWhisperModel ~ = %q, want %q", got, custom)
	}
	_ = os.Remove(large)
	if got := resolveWhisperModel("", home); got != small {
		t.Fatalf("resolveWhisperModel fallback = %q, want small", got)
	}
}
