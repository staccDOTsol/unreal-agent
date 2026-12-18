package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Accessibility-tree observation (skyax) is the primary context source for
// on-screen text: exact UI strings/roles/bounds from every visible app, with
// Vision OCR kept as fallback for webviews/canvases that expose little AX.

type skyAXScreen struct {
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	W    float64 `json:"w"`
	H    float64 `json:"h"`
	Main bool    `json:"main"`
}

type skyAXWindow struct {
	Title string  `json:"title"`
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	W     float64 `json:"w"`
	H     float64 `json:"h"`
}

type skyAXItem struct {
	Text      string  `json:"text"`
	Role      string  `json:"role"`
	X         float64 `json:"x"`
	Y         float64 `json:"y"`
	W         float64 `json:"w"`
	H         float64 `json:"h"`
	HasBounds bool    `json:"has_bounds"`
}

type skyAXApp struct {
	App     string        `json:"app"`
	PID     int           `json:"pid"`
	Windows []skyAXWindow `json:"windows"`
	Items   []skyAXItem   `json:"items"`
}

type skyAXResult struct {
	Screens []skyAXScreen `json:"screens"`
	Apps    []skyAXApp    `json:"apps"`
}

func parseSkyAX(data []byte) skyAXResult {
	var res skyAXResult
	_ = json.Unmarshal(data, &res)
	return res
}

func runSkyAXLocal() skyAXResult {
	bin := skyBin("skyax")
	if _, err := os.Stat(bin); err != nil {
		return skyAXResult{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin).Output()
	if err != nil {
		return skyAXResult{}
	}
	return parseSkyAX(out)
}

func runSkyAXPeer(home, alias string) skyAXResult {
	ctx, cancel := context.WithTimeout(context.Background(), 3500*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh", append(sshBaseArgs(home), alias, "~/.unreal-agent/bin/skyax")...)
	cmd.Env = append(os.Environ(), "HOME="+home)
	out, err := cmd.Output()
	if err != nil {
		return skyAXResult{}
	}
	return parseSkyAX(out)
}

func (res skyAXResult) mainBounds() (float64, float64) {
	for _, s := range res.Screens {
		if s.Main && s.W > 0 && s.H > 0 {
			return s.W, s.H
		}
	}
	for _, s := range res.Screens {
		if s.W > 0 && s.H > 0 {
			return s.W, s.H
		}
	}
	return 1728, 1117
}

var axNoiseRoles = map[string]bool{
	"AXScrollBar": true, "AXValueIndicator": true, "AXSplitter": true,
	"AXImage": true, "AXUnknown": true, "AXGroup": true, "AXCell": true,
	"AXRow": true, "AXOutline": true, "AXTable": true, "AXColumn": true,
	"AXApplication": true, "AXMenuBar": true, "AXMenuBarItem": true,
	"AXMenu": true, "AXMenuItem": true, "AXButton": true, "AXPopUpButton": true,
	"AXToolbar": true, "AXMenuButton": true,
}

func cleanAXText(t string) string {
	t = strings.Join(strings.Fields(t), " ")
	hasLetter := false
	digitCount := 0
	for _, r := range t {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			hasLetter = true
			break
		}
		if r >= '0' && r <= '9' {
			digitCount++
		}
	}
	if !hasLetter && digitCount < 4 {
		return ""
	}
	if len([]rune(t)) > 90 {
		t = string([]rune(t)[:90]) + "…"
	}
	return t
}

func pushAXText(out []string, seen map[string]bool, t string, max int) []string {
	t = cleanAXText(t)
	if len([]rune(t)) < 2 {
		return out
	}
	k := strings.ToLower(t)
	if seen[k] {
		return out
	}
	seen[k] = true
	return append(out, t)
}

// laneTextsFromAX returns the exact AX strings whose element centers fall in
// quadrant q of the main screen, ordered as returned by skyax.
func laneTextsFromAX(res skyAXResult, q int, max int) []string {
	sw, sh := res.mainBounds()
	out := []string{}
	seen := map[string]bool{}
	for _, app := range res.Apps {
		for _, it := range app.Items {
			if axNoiseRoles[it.Role] {
				continue
			}
			if !it.HasBounds || it.W <= 0 || it.H <= 0 {
				continue
			}
			nx := (it.X + it.W/2) / sw
			ny := (it.Y + it.H/2) / sh
			if nx < 0 || nx > 1 || ny < 0 || ny > 1 {
				continue
			}
			if quadrantOfNorm(nx, ny) != q {
				continue
			}
			out = pushAXText(out, seen, it.Text, max)
			if len(out) >= max {
				return out
			}
		}
	}
	return out
}

// axTextsForTarget returns exact AX text for the app/window matching target.
func axTextsForTarget(res skyAXResult, target string, max int) []string {
	q := strings.ToLower(strings.TrimSpace(target))
	if q == "" {
		return nil
	}
	out := []string{}
	seen := map[string]bool{}
	for _, app := range res.Apps {
		appLow := strings.ToLower(app.App)
		windowMatch := false
		for _, w := range app.Windows {
			if strings.Contains(strings.ToLower(w.Title), q) || strings.Contains(q, appLow) && appLow != "" {
				windowMatch = true
			}
		}
		if !strings.Contains(appLow, q) && !strings.Contains(q, appLow) && !windowMatch {
			continue
		}
		for _, it := range app.Items {
			if axNoiseRoles[it.Role] {
				continue
			}
			out = pushAXText(out, seen, it.Text, max)
			if len(out) >= max {
				return out
			}
		}
	}
	return out
}

func mergeTextLists(lists ...[]string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, l := range lists {
		for _, t := range l {
			t = cleanAXText(t)
			if len([]rune(t)) < 2 {
				continue
			}
			k := strings.ToLower(t)
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, t)
		}
	}
	return out
}

// axClickableLines returns exact accessibility targets (tabs, buttons, links,
// fields) with picture coordinates so the agent clicks the real element
// instead of guessing from blurry screenshot OCR.
func axClickableLines(res skyAXResult, picW, picH, max int) []string {
	sw, sh := res.mainBounds()
	out := []string{}
	seen := map[string]bool{}
	clickRoles := map[string]bool{
		"AXRadioButton": true, "AXButton": true, "AXLink": true, "AXTextField": true,
		"AXCheckBox": true, "AXTabGroup": false, "AXMenuItem": false,
	}
	for _, app := range res.Apps {
		for _, it := range app.Items {
			if !clickRoles[it.Role] || !it.HasBounds || it.W <= 0 || it.H <= 0 {
				continue
			}
			t := strings.Join(strings.Fields(it.Text), " ")
			if len([]rune(t)) < 2 || len([]rune(t)) > 60 {
				continue
			}
			nx := (it.X + it.W/2) / sw
			ny := (it.Y + it.H/2) / sh
			if nx < 0 || nx > 1 || ny < 0 || ny > 1 {
				continue
			}
			px, py := int(nx*float64(picW)), int(ny*float64(picH))
			key := fmt.Sprintf("%d,%d:%s", px, py, strings.ToLower(t))
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, fmt.Sprintf("%d,%d: %s [%s]", px, py, t, strings.TrimPrefix(it.Role, "AX")))
			if len(out) >= max {
				return out
			}
		}
	}
	return out
}
