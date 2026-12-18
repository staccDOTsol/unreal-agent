package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Concrete phone action paths: instead of sending repair/dev requests through
// the generic 5-step screen-click loop, route them to deterministic handlers
// that check/repair the voice+Skydive services, or enqueue a persistent
// workflow for longer development tasks.

func containsAnySub(low string, subs []string) bool {
	for _, s := range subs {
		if strings.Contains(low, s) {
			return true
		}
	}
	return false
}

func mentionsBothMacs(low string) bool {
	return containsAnySub(low, []string{"both mac", "both computers", "both machine", "mac2", "mac 2", "mac two", "other mac", "other computer", "williams"})
}

func isRepairIntent(prompt string) bool {
	low := strings.ToLower(prompt)
	repair := containsAnySub(low, []string{
		"fix", "repair", "functional", "working", "work properly", "to work", "broken",
		"diagnose", "troubleshoot", "restart", "reconnect", "not working", "isn't working",
		"is not working", "status", "offline", "dead", "failed",
	})
	if !repair {
		return false
	}
	return containsAnySub(low, []string{
		"skydive", "sky dive", "skyline", "skyphone", "sky phone", "voice", "mic",
		"microphone", "engine", "mac", "macs", "mac2", "mac 2", "computer", "setup",
	})
}

func isWorkflowTakeoverIntent(prompt string) bool {
	low := strings.ToLower(prompt)
	if strings.Contains(low, "take over") {
		return true
	}
	if containsAnySub(low, []string{"dev workflow", "development workflow", "workflow"}) {
		return containsAnySub(low, []string{"take", "handle", "run", "start", "continue", "manage", "own", "resume", "do", "work on"})
	}
	return false
}

func localEngineStatus() (map[string]any, bool) {
	client := &http.Client{Timeout: 800 * time.Millisecond}
	resp, err := client.Get("http://127.0.0.1:8599/status")
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	var st map[string]any
	if json.NewDecoder(resp.Body).Decode(&st) != nil {
		return nil, false
	}
	return st, true
}

func skydiveMenuClick(item string) {
	script := fmt.Sprintf(`tell application "System Events"
  tell process "Skydive"
    if exists menu item %q of menu 1 of menu bar item "Session" of menu bar 1 then
      click menu item %q of menu 1 of menu bar item "Session" of menu bar 1
    end if
  end tell
end tell`, item, item)
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	_ = exec.CommandContext(ctx, "osascript", "-e", script).Run()
}

func localDC(st map[string]any) (dc, video bool) {
	if st == nil {
		return false, false
	}
	dc, _ = st["dc"].(bool)
	if vp, ok := st["videoPkt"].(bool); ok {
		video = vp
	}
	// Some status snapshots expose videoPkt as a count instead of bool.
	if !video {
		if n, ok := st["videoPkt"].(float64); ok && n > 0 {
			video = true
		}
	}
	return dc, video
}

func mac2EngineStatus() (dc, video bool, ok bool) {
	home := skyHome
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	args := append(sshBaseArgs(home), "mac2", "curl -s -m 1 http://127.0.0.1:8599/status")
	out, err := exec.CommandContext(ctx, "ssh", args...).Output()
	if err != nil {
		return false, false, false
	}
	s := strings.TrimSpace(string(out))
	if s == "" {
		return false, false, false
	}
	var st map[string]any
	if json.Unmarshal([]byte(s), &st) != nil {
		return false, false, false
	}
	dc, video = localDC(st)
	return dc, video, true
}

// runPhoneRepairAction handles "get Skydive functional on both Macs", "fix
// Skyline on this Mac", etc: checks the real service state, reconnects
// Skydive if needed (Start Voice -> wait -> Stop Voice so the mic stays off),
// and reports concise truthful status from Mac1 and optionally Mac2.
func runPhoneRepairAction(prompt string, superseded func() bool) (string, bool) {
	if !isRepairIntent(prompt) {
		return "", false
	}
	t0 := time.Now()
	low := strings.ToLower(prompt)
	checkM2 := mentionsBothMacs(low)
	type m2res struct {
		dc, video, ok bool
	}
	m2ch := make(chan m2res, 1)
	if checkM2 {
		go func() {
			dc, video, ok := mac2EngineStatus()
			m2ch <- m2res{dc, video, ok}
		}()
	}
	st, ok := localEngineStatus()
	dc, video := localDC(st)
	repaired := false
	if ok && !dc && (superseded == nil || !superseded()) {
		// Ensure Skydive is running, then nudge Session > Start Voice.
		if exec.Command("pgrep", "-f", "Skydive.app/Contents/MacOS/Skydive").Run() != nil {
			home := skyHome
			if home == "" {
				home, _ = os.UserHomeDir()
			}
			_ = exec.Command("open", "-n", home+"/.codex/skydive/Skydive.app").Run()
			time.Sleep(1800 * time.Millisecond)
		}
		skydiveMenuClick("Start Voice")
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if superseded != nil && superseded() {
				return "", false
			}
			time.Sleep(300 * time.Millisecond)
			if s2, ok2 := localEngineStatus(); ok2 {
				if d2, v2 := localDC(s2); d2 {
					st, dc, video = s2, d2, v2
					repaired = true
					break
				}
			}
		}
		// Keep Mac mic off while SkyPhone owns voice.
		if dc && !localListenEnabled.Load() {
			skydiveMenuClick("Stop Voice")
		}
	}
	if superseded != nil && superseded() {
		return "", false
	}
	var parts []string
	switch {
	case !ok:
		parts = append(parts, "Mac1 engine status unreachable")
	case dc:
		if repaired {
			parts = append(parts, "Mac1 Skydive reconnected, video live")
		} else if video {
			parts = append(parts, "Mac1 Skydive connected, video live")
		} else {
			parts = append(parts, "Mac1 Skydive connected, waiting for video")
		}
	default:
		parts = append(parts, "Mac1 Skydive still disconnected")
	}
	if !localListenEnabled.Load() {
		parts = append(parts, "Mac mic off")
	}
	if checkM2 {
		select {
		case r := <-m2ch:
			switch {
			case !r.ok:
				parts = append(parts, "Mac2 unreachable")
			case r.dc && r.video:
				parts = append(parts, "Mac2 online, session and video live")
			case r.dc:
				parts = append(parts, "Mac2 online, session live, video starting")
			default:
				parts = append(parts, "Mac2 reachable, engine up, session down")
			}
		case <-time.After(3500 * time.Millisecond):
			parts = append(parts, "Mac2 check timed out")
		}
	}
	ans := shortenSpoken(cleanAnswer(strings.Join(parts, "; ")+"."), 220)
	logf(`{"phone_action_repair":true,"prompt":%q,"answer":%q,"repaired":%v,"ms":%d}`, prompt, ans, repaired, time.Since(t0).Milliseconds())
	return ans, true
}

// runPhoneWorkflowAction handles "take over my development workflow" etc by
// enqueuing a real persistent workflow immediately (visible in SkyPhone Tasks)
// instead of running a slow generic screen-click loop inline.
func runPhoneWorkflowAction(prompt string, superseded func() bool) (string, bool) {
	if !isWorkflowTakeoverIntent(prompt) {
		return "", false
	}
	if superseded != nil && superseded() {
		return "", false
	}
	t0 := time.Now()
	title := "Development workflow takeover"
	low := strings.ToLower(prompt)
	if !containsAnySub(low, []string{"dev workflow", "development workflow", "code", "coding"}) {
		title = "Phone workflow takeover"
	}
	wf := createWorkflowScheduled(prompt, title, []string{prompt}, "")
	ans := fmt.Sprintf("Started workflow %s — track it in Tasks.", wf.ID)
	logf(`{"phone_action_workflow":true,"prompt":%q,"workflow":%q,"answer":%q,"ms":%d}`, prompt, wf.ID, ans, time.Since(t0).Milliseconds())
	return ans, true
}
