package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Agent-in-the-loop computer-use API: the agent (any LLM/harness) observes
// via /obs and acts via /act, receiving executed command feedback.

var actSeq int64
var keepaliveOnce sync.Once
var inspectMu sync.Mutex
var inspectAt time.Time
var lastActAt time.Time

func startCUKeepalive() {
	keepaliveOnce.Do(func() {
		go func() {
			for {
				time.Sleep(1200 * time.Millisecond)
				// Only keep the turn warm during an active computer-use burst;
				// idle keepalive inspect.started drives the app CPU up (fans!).
				if time.Since(lastActAt) > 2500*time.Millisecond {
					continue
				}
				micMu.Lock()
				dc := currentDC
				busy := micBusy
				micMu.Unlock()
				if dc == nil || busy {
					continue
				}
				ts := latestFrameNTPms()
				ev := map[string]any{"type": "computer.inspect.started", "event_id": "event_" + randomID(), "input_video_capture_ntp_ms": ts}
				b, _ := json.Marshal(ev)
				_ = dc.SendText(string(b))
			}
		}()
	})
}

type obsItem struct {
	Text string  `json:"text"`
	X    int     `json:"x"`
	Y    int     `json:"y"`
	NX   float64 `json:"nx"`
	NY   float64 `json:"ny"`
}

func cuObserve(includePNG bool) map[string]any {
	picW, picH := pictureSize()
	obs := observeScreen()
	items := []obsItem{}
	for _, it := range obs.Items {
		txt := strings.TrimSpace(it.Text)
		if txt == "" {
			continue
		}
		items = append(items, obsItem{Text: txt, X: clampInt(int(it.NX*float64(picW)), 0, picW-1), Y: clampInt(int(it.NY*float64(picH)), 0, picH-1), NX: it.NX, NY: it.NY})
	}
	out := map[string]any{"ok": true, "picture_w": picW, "picture_h": picH, "app": obs.App, "windows": obs.Windows, "items": items, "screenshot": "/tmp/sky_cu.png"}
	if includePNG {
		if data, err := os.ReadFile("/tmp/sky_cu.png"); err == nil {
			out["png_base64"] = base64.StdEncoding.EncodeToString(data)
		}
	}
	return out
}

func handleObs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	include := r.URL.Query().Get("png") == "1"
	_ = json.NewEncoder(w).Encode(cuObserve(include))
}

// execCUCommand runs one computer.commands update against the live session
// with an in-memory result bus (near-realtime feedback) and calibrated frame
// timestamp fast path. Falls back to a wider timestamp scan if needed.
func execCUCommand(name string, cmd any) map[string]any {
	micMu.Lock()
	dc := currentDC
	micMu.Unlock()
	if dc == nil {
		// near-realtime: wait for a live data channel only (never for a busy turn)
		dl := time.Now().Add(12 * time.Second)
		for time.Now().Before(dl) {
			time.Sleep(80 * time.Millisecond)
			micMu.Lock()
			dc = currentDC
			micMu.Unlock()
			if dc != nil {
				break
			}
		}
	}
	if dc == nil {
		return map[string]any{"ok": false, "error": "no live Skydive session"}
	}
	startCUKeepalive()
	seq := atomic.AddInt64(&actSeq, 1)
	cidBase := fmt.Sprintf("act_%s_%d", sanitizeName(name), seq)
	marker := cidBase + "_"
	sentAt := time.Now()
	lastActAt = time.Now()
	mirrorRemoteInk(cmd)
	// drain stale results so we can find ours
drain:
	for {
		select {
		case <-resultCh:
		default:
			break drain
		}
	}
	// one inspect per ~1s keeps the app's turn context warm
	inspectMu.Lock()
	if time.Since(inspectAt) > 900*time.Millisecond {
		ts := latestFrameNTPms()
		iev, _ := json.Marshal(map[string]any{"type": "computer.inspect.started", "event_id": "event_" + randomID(), "input_video_capture_ntp_ms": ts})
		_ = dc.SendText(string(iev))
		inspectAt = time.Now()
	}
	inspectMu.Unlock()

	send := func(vals []int64) {
		updates := []map[string]any{}
		for _, tsv := range vals {
			updates = append(updates, map[string]any{
				"op": "ready", "command_id": fmt.Sprintf("%s%d", marker, tsv),
				"input_video_capture_ntp_ms": tsv, "command": cmd,
			})
		}
		ev := map[string]any{"type": "computer.commands", "event_id": "event_" + randomID(), "batch_seq": nextBatchSeq(), "updates": updates}
		cb, _ := json.Marshal(ev)
		_ = dc.SendText(string(cb))
	}
	// wait for our result (or deadline) while optionally sending more scans
	waitResult := func(timeout time.Duration) (map[string]any, bool) {
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			select {
			case r := <-resultCh:
				if r.At.Before(sentAt) || !strings.HasPrefix(r.ID, marker) {
					continue
				}
				res := map[string]any{"ok": r.Status == "succeeded" || r.Status == "interrupted", "name": name, "command_id_base": cidBase, "command_id": r.ID, "status": r.Status, "code": r.Code, "error": r.Msg, "latency_ms": time.Since(sentAt).Milliseconds()}
				return res, true
			case <-time.After(8 * time.Millisecond):
			}
		}
		return nil, false
	}

	// Fast path: replay around the last accepted frame timestamp (+ small drift).
	frameMu.Lock()
	kts, kat := knownFrameTS, knownFrameAt
	frameMu.Unlock()
	if kts > 0 && time.Since(kat) < 5*time.Second {
		elapsed := time.Since(kat).Milliseconds()
		lo := kts - 4
		hi := kts + elapsed + 12
		if hi-lo > 60 {
			lo = kts + elapsed - 20
			hi = kts + elapsed + 40
		}
		var vals []int64
		for t := lo; t <= hi; t++ {
			vals = append(vals, t)
		}
		send(vals)
		if res, ok := waitResult(140 * time.Millisecond); ok {
			return res
		}
	}
	// Standard path: 1ms scan across a fresh window, sending chunks and
	// polling the result bus between chunks (low latency on first hit).
	base := latestFrameNTPms()
	for b := int64(-1000); b < 150; b += 100 {
		var vals []int64
		for k := 0; k < 100; k++ {
			vals = append(vals, base+b+int64(k))
		}
		send(vals)
		if res, ok := waitResult(55 * time.Millisecond); ok {
			return res
		}
	}
	if res, ok := waitResult(150 * time.Millisecond); ok {
		return res
	}
	return map[string]any{"ok": false, "name": name, "command_id_base": cidBase, "error": "no command result (stale frame / session closed)", "latency_ms": time.Since(sentAt).Milliseconds()}
}

var nameSanitizeRE = regexp.MustCompile(`[^a-zA-Z0-9_]`)

func sanitizeName(s string) string {
	s = nameSanitizeRE.ReplaceAllString(s, "")
	if s == "" {
		s = "cmd"
	}
	return s
}

// handleAct accepts either {"name":..,"command":{...}} or a shorthand
// {"tool":"click","x":..,"y":..,...} / {"tool":"type","text":..}.
func handleAct(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var req map[string]any
	if json.Unmarshal(body, &req) != nil {
		http.Error(w, "bad json", 400)
		return
	}
	name, _ := req["name"].(string)
	var cmd any
	if c, ok := req["command"]; ok {
		cmd = c
	} else {
		tool, _ := req["tool"].(string)
		cmd, _ = actionToCommand(tool, req, 1024, 660)
	}
	if cmd == nil {
		http.Error(w, "missing command/tool", 400)
		return
	}
	if name == "" {
		name = "act"
	}
	res := execCUCommand(name, cmd)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

// handleAgent runs the observe->decide->act loop for an explicit goal (the
// caller/agent asked for it; nothing autonomous runs on normal prompts).
func handleAgent(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text string `json:"text"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || strings.TrimSpace(req.Text) == "" {
		http.Error(w, "bad json", 400)
		return
	}
	answer, summary := runComputerUseAccount(req.Text)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "answer": answer, "steps": summary})
}

// runComputerUseAccount wraps runComputerUse feeding commands through
// execCUCommand so the agent loop works even outside an app prompt turn.
func runComputerUseAccount(goal string) (string, string) {
	send := func(name string, cmd any, stale ...bool) {
		_ = execCUCommand(name, cmd)
	}
	return runComputerUse(goal, send, 3)
}

// inkMirrorQueue is a per-host FIFO so mirrored strokes, text lines and the
// closing clear arrive at the remote overlay in the same order they were
// applied locally. Without this, a clear launched in its own goroutine can win
// the race against an earlier ink stroke and leave stale marks on the remote.
type inkMirrorQueue struct {
	mu    sync.Mutex
	cond  *sync.Cond
	items [][]byte
}

func newInkMirrorQueue() *inkMirrorQueue {
	q := &inkMirrorQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *inkMirrorQueue) push(data []byte) {
	q.mu.Lock()
	q.items = append(q.items, data)
	// Bound memory if a host has been unreachable for a long burst; keep the
	// newest commands (including the final clear).
	if len(q.items) > 256 {
		q.items = q.items[len(q.items)-256:]
	}
	q.cond.Signal()
	q.mu.Unlock()
}

func (q *inkMirrorQueue) pop() []byte {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) == 0 {
		q.cond.Wait()
	}
	item := q.items[0]
	q.items = q.items[1:]
	return item
}

var (
	inkMirrorMu      sync.Mutex
	inkMirrorQueues  = map[string]*inkMirrorQueue{}
	sendInkMirrorSSH = defaultSendInkMirrorSSH // test seam
)

func inkQueueFor(host string) *inkMirrorQueue {
	inkMirrorMu.Lock()
	defer inkMirrorMu.Unlock()
	q := inkMirrorQueues[host]
	if q == nil {
		q = newInkMirrorQueue()
		inkMirrorQueues[host] = q
		go func(h string, queue *inkMirrorQueue) {
			for {
				data := queue.pop()
				sendInkMirrorSSH(h, data)
			}
		}(host, q)
	}
	return q
}

func defaultSendInkMirrorSSH(host string, data []byte) {
	home, _ := os.UserHomeDir()
	args := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=3", "-o", "StrictHostKeyChecking=accept-new"}
	if home != "" {
		if _, err := os.Stat(home + "/.ssh/config"); err == nil {
			args = append(args, "-F", home+"/.ssh/config")
		}
		if _, err := os.Stat(home + "/.ssh/id_ed25519"); err == nil {
			args = append(args, "-i", home+"/.ssh/id_ed25519")
		}
	}
	args = append(args, host, "curl -s -m 2 -X POST -H 'Content-Type: application/json' --data-binary @- http://127.0.0.1:8791/ink")
	c := exec.Command("ssh", args...)
	c.Stdin = bytes.NewReader(data)
	_ = c.Run()
}

// mirrorRemoteInk forwards ink/clear commands to remote Mac overlays deployed
// via `divebar remote deploy`-style RemoteInk.app + ink_server (port 8791).
// Commands are enqueued in call order on a per-host FIFO worker.
func mirrorRemoteInk(cmd any) {
	m, ok := cmd.(map[string]any)
	if !ok {
		return
	}
	t, _ := m["type"].(string)
	if t != "computer.ink" && t != "computer.annotations.clear" {
		return
	}
	hosts := skyCfg.Screencontroller.Hosts
	if len(hosts) == 0 {
		return
	}
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	for _, h := range hosts {
		inkQueueFor(h).push(append([]byte(nil), b...))
	}
}
