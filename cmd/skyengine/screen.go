package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	xdraw "golang.org/x/image/draw"
)

// H264 RTP depacketizer for the screen video stream Skydive sends us. The
// engine runs as root without Screen Recording TCC on mac1, but the app's own
// capture already has permission, so we decode its H.264 stream into a PNG for
// OCR instead of calling screencapture.
var (
	h264Mu       sync.Mutex
	h264GOP      []byte // Annex-B bytes from most recent SPS/IDR through latest AU
	h264AU       []byte // current access unit being assembled
	h264AUHasSPS bool
	h264FU       []byte // in-progress FU-A NAL
	h264Frames   int
	screenFeed   chan []byte
)

// startScreenDecoderLocked launches a persistent ffmpeg decoder that turns
// the live H.264 stream into /tmp/sky_cu_live.png (last frame wins).
func startScreenDecoderLocked() {
	if screenFeed != nil {
		return
	}
	feed := make(chan []byte, 256)
	screenFeed = feed
	go func() {
		cmd := exec.Command("ffmpeg", "-y", "-loglevel", "error", "-f", "h264", "-i", "pipe:0", "-vf", "fps=3,scale=1600:-2", "-update", "1", "/tmp/sky_cu_live.png")
		stdin, err := cmd.StdinPipe()
		if err != nil {
			h264Mu.Lock()
			if screenFeed == feed {
				screenFeed = nil
			}
			h264Mu.Unlock()
			return
		}
		if err := cmd.Start(); err != nil {
			h264Mu.Lock()
			if screenFeed == feed {
				screenFeed = nil
			}
			h264Mu.Unlock()
			return
		}
		for b := range feed {
			if _, werr := stdin.Write(b); werr != nil {
				break
			}
		}
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		h264Mu.Lock()
		if screenFeed == feed {
			screenFeed = nil
		}
		h264Mu.Unlock()
	}()
}

func h264OnRTP(payload []byte, marker bool) {
	if len(payload) == 0 {
		return
	}
	h264Mu.Lock()
	defer h264Mu.Unlock()
	appendNAL := func(nal []byte) {
		if len(nal) == 0 {
			return
		}
		if nal[0]&0x1f == 7 { // SPS
			h264AUHasSPS = true
		}
		h264AU = append(h264AU, 0, 0, 0, 1)
		h264AU = append(h264AU, nal...)
	}
	typ := payload[0] & 0x1f
	switch {
	case typ >= 1 && typ <= 23:
		appendNAL(payload)
	case typ == 24: // STAP-A
		b := payload[1:]
		for len(b) >= 2 {
			sz := int(binary.BigEndian.Uint16(b[:2]))
			b = b[2:]
			if sz <= 0 || sz > len(b) {
				break
			}
			appendNAL(b[:sz])
			b = b[sz:]
		}
	case typ == 28: // FU-A
		if len(payload) < 3 {
			break
		}
		hdr := payload[1]
		start := hdr&0x80 != 0
		end := hdr&0x40 != 0
		ntype := hdr & 0x1f
		if start {
			h264FU = h264FU[:0]
			h264FU = append(h264FU, (payload[0]&0xe0)|ntype)
		}
		if len(h264FU) > 0 {
			h264FU = append(h264FU, payload[2:]...)
		}
		if end && len(h264FU) > 0 {
			appendNAL(h264FU)
			h264FU = h264FU[:0]
		}
	case typ == 25: // STAP-B (rare)
		b := payload[3:]
		for len(b) >= 2 {
			sz := int(binary.BigEndian.Uint16(b[:2]))
			b = b[2:]
			if sz <= 0 || sz > len(b) {
				break
			}
			appendNAL(b[:sz])
			b = b[sz:]
		}
	}
	if marker && len(h264AU) > 0 {
		if h264AUHasSPS {
			h264GOP = h264GOP[:0]
		}
		auCopy := append([]byte(nil), h264AU...)
		h264GOP = append(h264GOP, h264AU...)
		h264AU = h264AU[:0]
		h264AUHasSPS = false
		h264Frames++
		if screenFeed == nil {
			startScreenDecoderLocked()
			if screenFeed != nil && len(h264GOP) > 0 && len(h264GOP) < 4<<20 {
				select {
				case screenFeed <- append([]byte(nil), h264GOP...):
				default:
				}
			}
		} else {
			select {
			case screenFeed <- auCopy:
			default:
			}
		}
		// Cap memory (~24MB = >100s at typical bitrate); trim at a start code.
		if len(h264GOP) > 24<<20 {
			drop := len(h264GOP) - 12<<20
			for drop < len(h264GOP)-4 {
				if h264GOP[drop] == 0 && h264GOP[drop+1] == 0 && h264GOP[drop+2] == 0 && h264GOP[drop+3] == 1 {
					break
				}
				drop++
			}
			h264GOP = append(h264GOP[:0], h264GOP[drop:]...)
		}
	}
}

// screenFrameFromVideo decodes the latest frame in the buffered H.264 GOP to
// path. Returns true on success. Singleflight + bounded frame count: without
// -frames:v N, ffmpeg can spin indefinitely on a live-captured annexb GOP
// (8s timeout each call), which stalled lane views and agent observations.
var screenDecodeMu sync.Mutex

func screenFrameFromVideo(path string) bool {
	copyFresh := func() bool {
		st, err := os.Stat("/tmp/sky_cu_live.png")
		if err != nil || st.Size() <= 1000 || time.Since(st.ModTime()) >= 4*time.Second {
			return false
		}
		data, rerr := os.ReadFile("/tmp/sky_cu_live.png")
		if rerr != nil || len(data) <= 1000 {
			return false
		}
		return os.WriteFile(path, data, 0o644) == nil
	}
	// fast path: persistent live decoder keeps /tmp/sky_cu_live.png fresh
	if copyFresh() {
		return true
	}
	h264Mu.Lock()
	buf := append([]byte(nil), h264GOP...)
	h264Mu.Unlock()
	if len(buf) < 200 {
		return false
	}
	screenDecodeMu.Lock()
	defer screenDecodeMu.Unlock()
	if copyFresh() {
		return true
	}
	src := "/tmp/sky_h264.annexb"
	if err := os.WriteFile(src, buf, 0o644); err != nil {
		return false
	}
	_ = os.Remove(path)
	// Default threads (all cores) + 30 frames (~0.2s wall); `-threads 2`
	// made the same decode take >3s, and 90 frames triples CPU for little gain.
	cmd := exec.Command("ffmpeg", "-y", "-loglevel", "error",
		"-f", "h264", "-i", src, "-an", "-vf", "scale=1600:-2", "-update", "1", "-frames:v", "30", path)
	var errBuf strings.Builder
	cmd.Stderr = &errBuf
	done := make(chan error, 1)
	go func() { done <- cmd.Run() }()
	select {
	case err := <-done:
		if err != nil {
			logf(`{"screen_ffmpeg_error":%q,"bytes":%d}`, strings.TrimSpace(errBuf.String()), len(buf))
			return false
		}
	case <-time.After(2 * time.Second):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		logf(`{"screen_ffmpeg_timeout":true,"bytes":%d}`, len(buf))
		return false
	}
	data, err := os.ReadFile(path)
	ok := err == nil && len(data) > 1000
	if ok {
		// refresh the shared live snapshot so concurrent observers reuse it
		_ = os.WriteFile("/tmp/sky_cu_live.png", data, 0o644)
	} else {
		logf(`{"screen_frame_missing":true,"bytes":%d,"stderr":%q}`, len(buf), strings.TrimSpace(errBuf.String()))
	}
	return ok
}

// isScreenQuery recognizes natural screen-awareness questions including
// "what's on my screen", "what do you see", "can you see both my mac
// screens?", "summarize my screens", etc.

// ---- window-by-window + all-visible-window screen model ----

type winInfo struct {
	ID           int     `json:"id"`
	App          string  `json:"app"`
	Title        string  `json:"title"`
	X            float64 `json:"x"`
	Y            float64 `json:"y"`
	W            float64 `json:"w"`
	H            float64 `json:"h"`
	HiddenBehind string  `json:"-"`
}

type screenRect struct {
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	W    float64 `json:"w"`
	H    float64 `json:"h"`
	Main bool    `json:"main"`
}

type skyWindowsInfo struct {
	Screens []screenRect `json:"screens"`
	Windows []winInfo    `json:"windows"`
}

func skyBin(name string) string {
	return strings.TrimRight(skyHome, "/") + "/.unreal-agent/bin/" + name
}

func getSkyWindowsLocal() skyWindowsInfo {
	var wi skyWindowsInfo
	out, err := exec.Command(skyBin("skywindows")).Output()
	if err != nil {
		return wi
	}
	_ = json.Unmarshal(out, &wi)
	return wi
}

func getSkyWindowsPeer(home, alias string) (skyWindowsInfo, error) {
	var wi skyWindowsInfo
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh", append(sshBaseArgs(home), alias, "~/.unreal-agent/bin/skywindows")...)
	cmd.Env = append(os.Environ(), "HOME="+home)
	out, err := cmd.Output()
	if err != nil {
		return wi, err
	}
	if json.Unmarshal(out, &wi) != nil {
		return wi, fmt.Errorf("bad skywindows json")
	}
	return wi, nil
}

// crowdApps returns the distinct app names of currently visible windows,
// front-to-back.
func crowdApps(wi skyWindowsInfo, limit int) []string {
	seen := map[string]bool{}
	var apps []string
	for _, w := range wi.Windows {
		app := strings.TrimSpace(w.App)
		if app == "" || seen[app] {
			continue
		}
		seen[app] = true
		apps = append(apps, app)
		if len(apps) >= limit {
			break
		}
	}
	return apps
}

func selectWindow(wi skyWindowsInfo, name string) (winInfo, bool) {
	needle := strings.ToLower(strings.TrimSpace(name))
	bestIdx := -1
	bestArea := 0.0
	for i, w := range wi.Windows {
		area := w.W * w.H
		if area < 120*80 {
			continue
		}
		hay := strings.ToLower(w.App + " " + w.Title)
		if needle != "" {
			if !strings.Contains(hay, needle) {
				continue
			}
			// prefer frontmost matching window (z-order is front-to-back)
			if bestIdx == -1 {
				bestIdx = i
			}
			continue
		}
		// no explicit target: skip the transparent Skydive overlay, pick
		// frontmost substantial app window
		if strings.EqualFold(strings.TrimSpace(w.App), "Skydive") {
			continue
		}
		if bestIdx == -1 || area > bestArea {
			bestIdx = i
			bestArea = area
		}
	}
	if bestIdx == -1 {
		return winInfo{}, false
	}
	return wi.Windows[bestIdx], true
}

func cropWindowPNG(fullPNG []byte, win winInfo, wi skyWindowsInfo, dest string) ([]byte, bool) {
	im, err := png.Decode(bytes.NewReader(fullPNG))
	if err != nil {
		return nil, false
	}
	b := im.Bounds()
	imgW, imgH := float64(b.Dx()), float64(b.Dy())
	// pick the screen containing the window center (fallback: main screen)
	var scr screenRect
	foundScr := false
	wcx, wcy := win.X+win.W/2, win.Y+win.H/2
	for _, sc := range wi.Screens {
		if wcx >= sc.X && wcx <= sc.X+sc.W && wcy >= sc.Y && wcy <= sc.Y+sc.H {
			scr = sc
			foundScr = true
			break
		}
	}
	if !foundScr {
		for _, sc := range wi.Screens {
			if sc.Main {
				scr = sc
				foundScr = true
				break
			}
		}
	}
	if !foundScr || scr.W <= 0 || scr.H <= 0 {
		scr = screenRect{X: 0, Y: 0, W: 1728, H: 1117, Main: true}
	}
	sx, sy := imgW/scr.W, imgH/scr.H
	x0 := int((win.X - scr.X) * sx)
	y0 := int((win.Y - scr.Y) * sy)
	x1 := int((win.X + win.W - scr.X) * sx)
	y1 := int((win.Y + win.H - scr.Y) * sy)
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x1 > b.Dx() {
		x1 = b.Dx()
	}
	if y1 > b.Dy() {
		y1 = b.Dy()
	}
	if x1-x0 < 20 || y1-y0 < 20 {
		return nil, false
	}
	crop := image.NewRGBA(image.Rect(0, 0, x1-x0, y1-y0))
	draw.Draw(crop, crop.Bounds(), im, image.Pt(b.Min.X+x0, b.Min.Y+y0), draw.Src)
	var buf bytes.Buffer
	if png.Encode(&buf, crop) != nil {
		return nil, false
	}
	_ = os.WriteFile(dest, buf.Bytes(), 0o644)
	return buf.Bytes(), true
}

func runSkyOCR(path string) screenObs {
	var obs screenObs
	out, err := exec.Command(skyBin("skyocr"), path).Output()
	if err != nil {
		return obs
	}
	_ = json.Unmarshal(out, &obs)
	return obs
}

// windowOcclusion estimates how much of win is covered by windows in front of
// it (front-to-back z-order) and returns the first covering app name.
func windowOcclusion(wi skyWindowsInfo, win winInfo) (float64, string) {
	area := win.W * win.H
	if area <= 0 {
		return 1, ""
	}
	occluded := 0.0
	first := ""
	found := false
	for _, f := range wi.Windows {
		if f.ID == win.ID {
			found = true
			break
		}
		ix := math.Max(0, math.Min(win.X+win.W, f.X+f.W)-math.Max(win.X, f.X))
		iy := math.Max(0, math.Min(win.Y+win.H, f.Y+f.H)-math.Max(win.Y, f.Y))
		if ix*iy > 0 {
			occluded += ix * iy
			if first == "" && !strings.EqualFold(f.App, win.App) {
				first = f.App
			}
		}
	}
	if !found {
		return 1, ""
	}
	vis := 1 - math.Min(occluded, area)/area
	return vis, first
}

// observeLocalWindow crops the requested window (or frontmost substantial
// window when name is empty) from the latest local screen frame and OCRs it.
func observeLocalWindow(name string) (winInfo, screenObs, bool) {
	wi := getSkyWindowsLocal()
	win, ok := selectWindow(wi, name)
	if !ok {
		return winInfo{}, screenObs{}, false
	}
	if vis, behind := windowOcclusion(wi, win); vis < 0.25 && behind != "" {
		win.HiddenBehind = behind
		return win, screenObs{}, true
	}
	fullPNG, err := os.ReadFile("/tmp/sky_cu.png")
	if err != nil {
		return win, screenObs{}, false
	}
	if _, ok := cropWindowPNG(fullPNG, win, wi, "/tmp/sky_window.png"); !ok {
		return win, screenObs{}, false
	}
	return win, runSkyOCR("/tmp/sky_window.png"), true
}

type peerWindowObs struct {
	Found bool
	App   string
	Title string
	Items []ocrItem
	Err   string
}

func observePeerWindow(home, alias, name string) peerWindowObs {
	wi, err := getSkyWindowsPeer(home, alias)
	if err != nil {
		return peerWindowObs{Err: err.Error()}
	}
	win, ok := selectWindow(wi, name)
	if !ok {
		return peerWindowObs{}
	}
	if vis, behind := windowOcclusion(wi, win); vis < 0.25 && behind != "" {
		return peerWindowObs{Found: true, App: win.App, Title: win.Title, Err: "hidden behind " + behind}
	}
	// fetch peer's full-screen frame (works on older peer engines: /obs?png=1)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh", append(sshBaseArgs(home), alias, "curl -s -m 5 'http://127.0.0.1:8599/obs?png=1'")...)
	cmd.Env = append(os.Environ(), "HOME="+home)
	out, err := cmd.Output()
	if err != nil {
		return peerWindowObs{Err: err.Error()}
	}
	var payload struct {
		PNGBase64 string `json:"png_base64"`
	}
	if json.Unmarshal(out, &payload) != nil || payload.PNGBase64 == "" {
		return peerWindowObs{Err: "no peer png"}
	}
	raw, derr := base64.StdEncoding.DecodeString(payload.PNGBase64)
	if derr != nil {
		return peerWindowObs{Err: "bad peer png"}
	}
	dest := "/tmp/sky_window_" + alias + ".png"
	if _, ok := cropWindowPNG(raw, win, wi, dest); !ok {
		return peerWindowObs{Err: "crop failed"}
	}
	obs := runSkyOCR(dest)
	return peerWindowObs{Found: true, App: win.App, Title: win.Title, Items: obs.Items}
}

// detectWindowTarget finds an explicitly mentioned app/window in a query.
func detectWindowTarget(low string, lists ...skyWindowsInfo) (string, bool) {
	wantWindow := strings.Contains(low, "window")
	if !wantWindow && !strings.Contains(low, "app") {
		return "", false
	}
	best := ""
	for _, wi := range lists {
		for _, w := range wi.Windows {
			app := strings.TrimSpace(w.App)
			if app == "" {
				continue
			}
			al := strings.ToLower(app)
			cands := []string{al}
			for _, f := range strings.Fields(al) {
				if len(f) >= 4 {
					cands = append(cands, f)
				}
			}
			for _, c := range cands {
				if len(c) >= 4 && strings.Contains(low, c) && len(c) > len(best) {
					best = app
				}
			}
		}
	}
	if best != "" {
		return best, true
	}
	if wantWindow {
		return "", true
	}
	return "", false
}

func isScreenQuery(low string) bool {
	l := strings.ToLower(strings.TrimSpace(low))
	if l == "" {
		return false
	}
	if strings.Contains(l, "what do you see") || strings.Contains(l, "what can you see") || strings.Contains(l, "what am i looking at") {
		return true
	}
	if strings.Contains(l, "window") && (strings.Contains(l, "what") || strings.Contains(l, "summarize") || strings.Contains(l, "read") || strings.Contains(l, "show") || strings.Contains(l, "tell") || strings.Contains(l, "see")) {
		return true
	}
	hasScreen := strings.Contains(l, "screen") || strings.Contains(l, "display")
	if !hasScreen {
		return false
	}
	for _, verb := range []string{"what", "see", "summarize", "summary", "describe", "read", "look", "show", "tell", "both", "on my", "on the"} {
		if strings.Contains(l, verb) {
			return true
		}
	}
	return false
}

// observePeerScreens fetches the latest screen OCR from peer engines' /obs
// endpoints over SSH (works even when screencontroller lacks TCC, because each
// peer's own Skydive app captures its screen into the engine's video decoder).
type peerScreen struct {
	Alias string
	Obs   screenObs
	PNG   []byte
	Err   string
}

func observePeerScreens(home string) []peerScreen {
	topoMu.RLock()
	nodes := append([]TopoNode(nil), topoSnapshot.Nodes...)
	topoMu.RUnlock()
	var peers []TopoNode
	for _, n := range nodes {
		if n.Online && !n.Self {
			peers = append(peers, n)
		}
	}
	if len(peers) == 0 {
		return nil
	}
	out := make([]peerScreen, len(peers))
	var wg sync.WaitGroup
	for i, n := range peers {
		i, n := i, n
		wg.Add(1)
		go func() {
			defer wg.Done()
			ps := peerScreen{Alias: n.Alias}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			args := append(sshBaseArgs(home), n.Alias, "curl -s -m 2 'http://127.0.0.1:8599/obs?png=1'")
			cmd := exec.CommandContext(ctx, "ssh", args...)
			cmd.Env = append(os.Environ(), "HOME="+home)
			data, err := cmd.Output()
			if err != nil {
				ps.Err = err.Error()
				out[i] = ps
				return
			}
			var payload struct {
				App       string    `json:"app"`
				Items     []ocrItem `json:"items"`
				PNGBase64 string    `json:"png_base64"`
			}
			if json.Unmarshal(data, &payload) != nil {
				ps.Err = "bad obs json"
				out[i] = ps
				return
			}
			ps.Obs = screenObs{App: payload.App, Items: payload.Items}
			if payload.PNGBase64 != "" {
				if raw, derr := base64.StdEncoding.DecodeString(payload.PNGBase64); derr == nil {
					ps.PNG = raw
				}
			}
			out[i] = ps
		}()
	}
	wg.Wait()
	return out
}

// fuseScreenPNGs composes the local screen plus peer screens (each decoded
// from its own Skydive video stream over SSH) into one horizontal canvas
// /tmp/sky_fused.png, a single image of every Mac's physical display.
func fuseScreenPNGs(local []byte, peers []peerScreen) ([]byte, error) {
	type namedImg struct {
		name string
		im   image.Image
	}
	var list []namedImg
	addImg := func(name string, raw []byte) {
		if len(raw) == 0 {
			return
		}
		if im, err := png.Decode(bytes.NewReader(raw)); err == nil && im.Bounds().Dy() > 0 && im.Bounds().Dx() > 0 {
			list = append(list, namedImg{name, im})
		}
	}
	addImg("this Mac", local)
	for _, p := range peers {
		if p.Err == "" {
			addImg(p.Alias, p.PNG)
		}
	}
	if len(list) == 0 {
		return nil, os.ErrNotExist
	}
	const targetH = 720
	const gap = 12
	widths := make([]int, len(list))
	totalW := 0
	for i, it := range list {
		b := it.im.Bounds()
		w := b.Dx() * targetH / max(1, b.Dy())
		if w < 1 {
			w = 1
		}
		widths[i] = w
		totalW += w
	}
	totalW += gap * (len(list) - 1)
	canvas := image.NewRGBA(image.Rect(0, 0, totalW, targetH))
	draw.Draw(canvas, canvas.Bounds(), image.NewUniform(image.White), image.Point{}, draw.Src)
	x := 0
	for i, it := range list {
		dst := image.Rect(x, 0, x+widths[i], targetH)
		xdraw.CatmullRom.Scale(canvas, dst, it.im, it.im.Bounds(), xdraw.Over, nil)
		x += widths[i] + gap
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, canvas); err != nil {
		return nil, err
	}
	data := buf.Bytes()
	_ = os.WriteFile("/tmp/sky_fused.png", data, 0o644)
	return data, nil
}

func screenAppLabel(obs screenObs) string {
	if strings.TrimSpace(obs.App) != "" {
		return strings.TrimSpace(obs.App)
	}
	return "unknown app"
}

// briefObs returns a short "App: item1, item2, item3" summary for multi-screen
// replies.
func briefObs(obs screenObs) string {
	seen := map[string]bool{}
	var parts []string
	for _, it := range obs.Items {
		t := strings.TrimSpace(it.Text)
		if len([]rune(t)) < 2 {
			continue
		}
		if len([]rune(t)) > 32 {
			t = string([]rune(t)[:32]) + "…"
		}
		k := strings.ToLower(t)
		if seen[k] {
			continue
		}
		seen[k] = true
		parts = append(parts, t)
		if len(parts) >= 3 {
			break
		}
	}
	lead := obs.App
	if lead == "" {
		lead = "screen"
	}
	if len(parts) == 0 {
		return lead + ": no readable text"
	}
	return lead + ": " + strings.Join(parts, ", ")
}

func summarizeObs(obs screenObs) string {
	if obs.App == "" && len(obs.Items) == 0 && len(obs.Windows) == 0 {
		return "I can't read your screen right now."
	}
	seen := map[string]bool{}
	var parts []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || len(s) < 2 {
			return
		}
		if len([]rune(s)) > 45 {
			s = string([]rune(s)[:45]) + "…"
		}
		k := strings.ToLower(s)
		if seen[k] {
			return
		}
		seen[k] = true
		parts = append(parts, s)
	}
	for _, it := range obs.Items {
		add(it.Text)
		if len(parts) >= 8 {
			break
		}
	}
	lead := "On your screen"
	if obs.App != "" {
		lead = "In " + obs.App + " on your screen"
	} else if len(obs.Windows) > 0 {
		lead = "On your screen (" + obs.Windows[0] + ")"
	}
	if len(parts) == 0 {
		return lead + ", I can see the window but no readable text."
	}
	return lead + " I can see: " + strings.Join(parts, "; ") + "."
}
