package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// laneView is one lane's organized slice of the visible space: a quadrant of
// one Mac's screen, with the apps/windows sitting in it and its OCR text.
type laneView struct {
	ID       string   `json:"id"`
	Screen   string   `json:"screen"`
	Machine  string   `json:"machine"`
	Quadrant int      `json:"quadrant"`
	Label    string   `json:"label"`
	Apps     []string `json:"apps"`
	OCR      []string `json:"ocr"`
	PNG      string   `json:"png"`
}

type laneViewsSnapshot struct {
	At    time.Time  `json:"at"`
	Lanes []laneView `json:"lanes"`
}

var (
	laneViewsMu   sync.RWMutex
	laneViewsSnap laneViewsSnapshot
)

const lanesDir = "/tmp/sky_lanes"

func lanesURL() string {
	if v := strings.TrimSpace(os.Getenv("SKY_LANES_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://127.0.0.1:8494"
}

func pushScreenFrameToLanes(screenID string, png []byte) error {
	if len(png) == 0 {
		return fmt.Errorf("empty frame")
	}
	req, err := http.NewRequest(http.MethodPost, lanesURL()+"/api/screens/"+screenID+"/frame", bytes.NewReader(png))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "image/png")
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("lanes frame status %d", resp.StatusCode)
	}
	return nil
}

func cropQuadrantPNG(full []byte, q int, dest string) ([]byte, error) {
	im, err := png.Decode(bytes.NewReader(full))
	if err != nil {
		return nil, err
	}
	b := im.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 2 || h < 2 {
		return nil, fmt.Errorf("tiny frame")
	}
	col, row := q%2, q/2
	x0, x1 := col*w/2, (col+1)*w/2
	y0, y1 := row*h/2, (row+1)*h/2
	crop := image.NewRGBA(image.Rect(0, 0, x1-x0, y1-y0))
	draw.Draw(crop, crop.Bounds(), im, image.Pt(b.Min.X+x0, b.Min.Y+y0), draw.Src)
	var buf bytes.Buffer
	if err := png.Encode(&buf, crop); err != nil {
		return nil, err
	}
	_ = os.WriteFile(dest, buf.Bytes(), 0o644)
	return buf.Bytes(), nil
}

func quadrantOfNorm(nx, ny float64) int {
	if nx < 0.5 && ny < 0.5 {
		return 0
	}
	if nx >= 0.5 && ny < 0.5 {
		return 1
	}
	if nx < 0.5 {
		return 2
	}
	return 3
}

func laneLabels() []string { return []string{"TL", "TR", "BL", "BR"} }

func laneOCRFromObs(obs screenObs, q int) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, it := range obs.Items {
		if quadrantOfNorm(it.NX, it.NY) != q {
			continue
		}
		t := strings.TrimSpace(it.Text)
		if len([]rune(t)) < 2 {
			continue
		}
		if len([]rune(t)) > 48 {
			t = string([]rune(t)[:48]) + "…"
		}
		k := strings.ToLower(t)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, t)
		if len(out) >= 6 {
			break
		}
	}
	return out
}

func laneAppsFromWindows(wi skyWindowsInfo, q int) []string {
	// Use the main screen bounds as the reference box for normalized centers.
	sw, sh := 1728.0, 1117.0
	for _, sc := range wi.Screens {
		if sc.Main && sc.W > 0 && sc.H > 0 {
			sw, sh = sc.W, sc.H
			break
		}
	}
	seen := map[string]bool{}
	apps := []string{}
	for _, w := range wi.Windows {
		if w.W < 40 || w.H < 40 {
			continue
		}
		nx := (w.X + w.W/2) / sw
		ny := (w.Y + w.H/2) / sh
		if quadrantOfNorm(nx, ny) != q {
			continue
		}
		app := strings.TrimSpace(w.App)
		if app == "" || seen[app] {
			continue
		}
		seen[app] = true
		apps = append(apps, app)
	}
	return apps
}

// refreshLaneViews proactively reorganizes the visible space of every online
// Mac into lane-wise views (2x2 quadrants, matching the lanes daemon): crops
// each lane PNG, records its visible apps + OCR, writes /tmp/sky_lanes, and
// pushes full-screen frames into the lanes service so its quadrant lanes slice
// live frames even when OS screen capture lacks TCC.
func refreshLaneViews(reason string) (int, error) {
	t0 := time.Now()
	home := skyHome
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if err := os.MkdirAll(lanesDir, 0o755); err != nil {
		return 0, err
	}
	localFull := "/tmp/sky_lane_local_full.png"
	if !screenFrameFromVideo(localFull) {
		return 0, fmt.Errorf("no local frame yet")
	}
	localPNG, err := os.ReadFile(localFull)
	if err != nil {
		return 0, err
	}
	// Fan out local OCR/AX/windows + every peer's obs/AX/windows concurrently:
	// previously sequential SSH calls made each lane refresh take ~5s.
	topoMu.RLock()
	nodes := append([]TopoNode(nil), topoSnapshot.Nodes...)
	topoMu.RUnlock()
	var aliases []string
	for _, n := range nodes {
		if n.Online && !n.Self {
			aliases = append(aliases, n.Alias)
		}
	}
	type peerData struct {
		wi skyWindowsInfo
		ax skyAXResult
	}
	pData := make([]peerData, len(aliases))
	var localWin skyWindowsInfo
	var localObs screenObs
	var localAX skyAXResult
	var peers []peerScreen
	var wg sync.WaitGroup
	wg.Add(3 + 1 + 2*len(aliases))
	go func() { defer wg.Done(); localWin = getSkyWindowsLocal() }()
	go func() { defer wg.Done(); localObs = runSkyOCR(localFull) }()
	go func() { defer wg.Done(); localAX = runSkyAXLocal() }()
	go func() { defer wg.Done(); peers = observePeerScreens(home) }()
	for i, alias := range aliases {
		i, alias := i, alias
		go func() { defer wg.Done(); pData[i].wi, _ = getSkyWindowsPeer(home, alias) }()
		go func() { defer wg.Done(); pData[i].ax = runSkyAXPeer(home, alias) }()
	}
	wg.Wait()
	peerByAlias := make(map[string]peerData, len(aliases))
	for i, alias := range aliases {
		peerByAlias[alias] = pData[i]
	}
	_ = pushScreenFrameToLanes("display-1", localPNG)

	var lanes []laneView
	labels := laneLabels()
	for q := 0; q < 4; q++ {
		dest := fmt.Sprintf("%s/display-1-q%d.png", lanesDir, q)
		_, _ = cropQuadrantPNG(localPNG, q, dest)
		apps := laneAppsFromWindows(localWin, q)
		if len(apps) == 0 && q == 0 && localObs.App != "" {
			apps = []string{localObs.App}
		}
		// Exact accessibility text first, Vision OCR as fallback/extra.
		texts := mergeTextLists(laneTextsFromAX(localAX, q, 5), laneOCRFromObs(localObs, q))
		if len(texts) > 10 {
			texts = texts[:10]
		}
		lanes = append(lanes, laneView{
			ID: fmt.Sprintf("display-1-q%d", q), Screen: "display-1", Machine: "this Mac",
			Quadrant: q, Label: labels[q], Apps: apps, OCR: texts, PNG: dest,
		})
	}

	for _, p := range peers {
		screenID := "remote-" + p.Alias
		pd := peerByAlias[p.Alias]
		wi, peerAX := pd.wi, pd.ax
		havePNG := len(p.PNG) > 0
		if havePNG {
			_ = pushScreenFrameToLanes(screenID, p.PNG)
		}
		// Even when the peer's video stream is down (e.g. Mac2 capture
		// permission/session issue), its accessibility tree + window list
		// over SSH still gives exact visible text for both-Mac answers.
		if !havePNG && len(peerAX.Apps) == 0 && len(wi.Windows) == 0 && len(p.Obs.Items) == 0 {
			continue
		}
		for q := 0; q < 4; q++ {
			dest := ""
			if havePNG {
				dest = fmt.Sprintf("%s/%s-q%d.png", lanesDir, screenID, q)
				_, _ = cropQuadrantPNG(p.PNG, q, dest)
			}
			texts := mergeTextLists(laneTextsFromAX(peerAX, q, 5), laneOCRFromObs(p.Obs, q))
			if len(texts) > 10 {
				texts = texts[:10]
			}
			lanes = append(lanes, laneView{
				ID: fmt.Sprintf("%s-q%d", screenID, q), Screen: screenID, Machine: p.Alias,
				Quadrant: q, Label: labels[q], Apps: laneAppsFromWindows(wi, q),
				OCR: texts, PNG: dest,
			})
		}
	}
	snap := laneViewsSnapshot{At: time.Now(), Lanes: lanes}
	data, _ := json.MarshalIndent(snap, "", " ")
	_ = os.WriteFile(lanesDir+"/index.json", data, 0o644)
	laneViewsMu.Lock()
	laneViewsSnap = snap
	laneViewsMu.Unlock()
	logf(`{"lane_views":true,"reason":%q,"lanes":%d,"peers":%d,"ax_apps":%d,"ms":%d}`, reason, len(lanes), len(peers), len(localAX.Apps), time.Since(t0).Milliseconds())
	return len(lanes), nil
}

// laneViewsLoop keeps the lane-wise views fresh: immediately at startup (once
// a video frame exists), then periodically.
func laneViewsLoop() {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := refreshLaneViews("startup"); err == nil {
			break
		}
		time.Sleep(1500 * time.Millisecond)
	}
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		_, _ = refreshLaneViews("periodic")
	}
}

func currentLaneViews() laneViewsSnapshot {
	laneViewsMu.RLock()
	defer laneViewsMu.RUnlock()
	snap := laneViewsSnap
	snap.Lanes = append([]laneView(nil), snap.Lanes...)
	return snap
}

// laneViewsSummary formats the latest organized lane-wise views for the agent.
func laneViewsSummary(maxLanes int) string {
	snap := currentLaneViews()
	if len(snap.Lanes) == 0 {
		return "(lane views not ready yet)"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Lane-wise views (auto-organized at %s):\n", snap.At.Format("15:04:05"))
	for i, lv := range snap.Lanes {
		if maxLanes > 0 && i >= maxLanes {
			break
		}
		fmt.Fprintf(&sb, "- lane %s [%s]: apps=%s", lv.ID, lv.Machine, strings.Join(lv.Apps, ", "))
		if len(lv.OCR) > 0 {
			fmt.Fprintf(&sb, "; visible text: %s", strings.Join(lv.OCR[:min(len(lv.OCR), 4)], " | "))
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

// agentReadTarget gathers detailed context for one app/window across this Mac
// and every online peer (crop + OCR of that window, or hidden-behind status).
func agentReadTarget(home, target string) string {
	target = strings.TrimSpace(target)
	if target == "" {
		return "No target given."
	}
	var parts []string
	localAX := runSkyAXLocal()
	if axTexts := axTextsForTarget(localAX, target, 8); len(axTexts) > 0 {
		parts = append(parts, "this Mac "+target+" (accessibility text): "+strings.Join(axTexts, " | "))
	}
	if win, obs, found := observeLocalWindow(target); found {
		if win.HiddenBehind != "" {
			parts = append(parts, "this Mac "+win.App+" is hidden behind "+win.HiddenBehind)
		} else {
			parts = append(parts, "this Mac "+win.App+" (window OCR): "+briefObs(obs))
		}
	}
	topoMu.RLock()
	nodes := append([]TopoNode(nil), topoSnapshot.Nodes...)
	topoMu.RUnlock()
	for _, n := range nodes {
		if !n.Online || n.Self {
			continue
		}
		if pres := observePeerWindow(home, n.Alias, target); pres.Found {
			if strings.HasPrefix(pres.Err, "hidden behind ") {
				parts = append(parts, n.Alias+" "+pres.App+" is "+pres.Err)
			} else if pres.Err != "" {
				parts = append(parts, n.Alias+" "+pres.App+": "+pres.Err)
			} else {
				parts = append(parts, n.Alias+" "+pres.App+": "+briefObs(screenObs{App: pres.App, Items: pres.Items}))
			}
		}
	}
	if len(parts) == 0 {
		// fall back to matching lane views by app name / OCR text
		low := strings.ToLower(target)
		for _, lv := range currentLaneViews().Lanes {
			for _, app := range lv.Apps {
				if strings.Contains(strings.ToLower(app), low) || strings.Contains(low, strings.ToLower(app)) {
					parts = append(parts, fmt.Sprintf("%s lane %s (%s): visible text: %s", lv.Machine, lv.ID, app, strings.Join(lv.OCR, " | ")))
					break
				}
			}
		}
	}
	if len(parts) == 0 {
		return "No window or lane matched " + target + ". " + laneViewsSummary(8)
	}
	return strings.Join(parts, "; ")
}
