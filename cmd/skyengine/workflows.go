package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Persistent workflow runner: long-running, multi-step computer-use jobs that
// survive engine restarts and can be monitored/controlled from SkyPhone over
// Tailscale (/api/workflows ...).

type WorkflowStep struct {
	Index       int    `json:"index"`
	Instruction string `json:"instruction"`
	Status      string `json:"status"` // pending|running|done|error
	Result      string `json:"result,omitempty"`
	StartedAt   string `json:"started_at,omitempty"`
	FinishedAt  string `json:"finished_at,omitempty"`
}

type Workflow struct {
	ID        string         `json:"id"`
	Title     string         `json:"title"`
	Goal      string         `json:"goal"`
	Status    string         `json:"status"` // queued|running|paused|done|error|cancelled
	Current   int            `json:"current"`
	Steps     []WorkflowStep `json:"steps"`
	Nudges    []string       `json:"nudges,omitempty"`
	Error     string         `json:"error,omitempty"`
	Schedule  string         `json:"schedule,omitempty"`
	LastRun   string         `json:"last_run,omitempty"`
	NextRun   string         `json:"next_run,omitempty"`
	CreatedAt string         `json:"created_at"`
	UpdatedAt string         `json:"updated_at"`
}

var (
	wfMu        sync.Mutex
	wfList      []*Workflow
	wfCancel    = map[string]bool{}
	wfQueue     = make(chan string, 64)
	wfStarted   bool
	wfPathCache string
)

func workflowPath() string {
	if wfPathCache != "" {
		return wfPathCache
	}
	home := skyHome
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	wfPathCache = filepath.Join(home, ".unreal-agent", "workflows.json")
	return wfPathCache
}

func nowISO() string { return time.Now().Format(time.RFC3339) }

func workflowSnapshotLocked(w *Workflow) Workflow {
	cp := *w
	cp.Steps = append([]WorkflowStep(nil), w.Steps...)
	cp.Nudges = append([]string(nil), w.Nudges...)
	return cp
}

func workflowSaveLocked() {
	list := make([]Workflow, 0, len(wfList))
	for _, w := range wfList {
		list = append(list, workflowSnapshotLocked(w))
	}
	data, err := json.MarshalIndent(list, "", " ")
	if err != nil {
		return
	}
	path := workflowPath()
	tmp := path + ".tmp"
	if os.WriteFile(tmp, data, 0o644) == nil {
		_ = os.Chmod(tmp, 0o644)
		_ = os.Rename(tmp, path)
	}
}

func workflowLoad() {
	path := workflowPath()
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var list []Workflow
	if json.Unmarshal(data, &list) != nil {
		return
	}
	wfMu.Lock()
	defer wfMu.Unlock()
	for i := range list {
		w := list[i]
		// Engine restarted while a workflow was running: requeue from the
		// current unfinished step instead of leaving it wedged.
		if w.Status == "running" {
			w.Status = "queued"
			for j := range w.Steps {
				if w.Steps[j].Status == "running" {
					w.Steps[j].Status = "pending"
				}
			}
		}
		cp := w
		wfList = append(wfList, &cp)
		if cp.Status == "queued" {
			select {
			case wfQueue <- cp.ID:
			default:
			}
		}
	}
}

func startWorkflowRunner() {
	wfMu.Lock()
	if wfStarted {
		wfMu.Unlock()
		return
	}
	wfStarted = true
	wfMu.Unlock()
	workflowLoad()
	go func() {
		for id := range wfQueue {
			runWorkflow(id)
		}
	}()
	go workflowSchedulerLoop()
}

// computeNextRun parses "every 15m"/"every 30s" or "daily HH:MM" schedules.
func computeNextRun(schedule string, from time.Time) (time.Time, bool) {
	s := strings.ToLower(strings.TrimSpace(schedule))
	if s == "" {
		return time.Time{}, false
	}
	if strings.HasPrefix(s, "every ") {
		d, err := time.ParseDuration(strings.TrimSpace(strings.TrimPrefix(s, "every ")))
		if err != nil || d < time.Second {
			return time.Time{}, false
		}
		return from.Add(d), true
	}
	if strings.HasPrefix(s, "daily ") {
		hm := strings.TrimSpace(strings.TrimPrefix(s, "daily "))
		parts := strings.Split(hm, ":")
		if len(parts) != 2 {
			return time.Time{}, false
		}
		h, err1 := strconv.Atoi(parts[0])
		m, err2 := strconv.Atoi(parts[1])
		if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
			return time.Time{}, false
		}
		loc := from.Location()
		next := time.Date(from.Year(), from.Month(), from.Day(), h, m, 0, 0, loc)
		if !next.After(from) {
			next = next.Add(24 * time.Hour)
		}
		return next, true
	}
	return time.Time{}, false
}

func workflowSchedulerLoop() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		checkScheduledWorkflows()
	}
}

func checkScheduledWorkflows() {
	now := time.Now()
	wfMu.Lock()
	var toRun []string
	for _, w := range wfList {
		if w.Schedule == "" {
			continue
		}
		if w.Status == "paused" || w.Status == "cancelled" {
			continue
		}
		if w.Status != "scheduled" {
			continue
		}
		if w.NextRun == "" {
			if nr, ok := computeNextRun(w.Schedule, now); ok {
				w.NextRun = nr.Format(time.RFC3339)
				w.UpdatedAt = nowISO()
			} else {
				continue
			}
		}
		nr, err := time.Parse(time.RFC3339, w.NextRun)
		if err != nil || now.Before(nr) {
			continue
		}
		// Spawn a fresh run instance from the schedule template.
		run := &Workflow{
			ID:        fmt.Sprintf("wf-%d", time.Now().UnixNano()),
			Title:     w.Title,
			Goal:      w.Goal,
			Status:    "queued",
			Steps:     make([]WorkflowStep, 0, len(w.Steps)),
			Nudges:    append([]string(nil), w.Nudges...),
			CreatedAt: nowISO(),
			UpdatedAt: nowISO(),
		}
		for i, st := range w.Steps {
			run.Steps = append(run.Steps, WorkflowStep{Index: i, Instruction: st.Instruction, Status: "pending"})
		}
		if len(run.Steps) == 0 {
			for i, instr := range planWorkflowSteps(w.Goal) {
				run.Steps = append(run.Steps, WorkflowStep{Index: i, Instruction: instr, Status: "pending"})
			}
		}
		w.LastRun = nowISO()
		if next, ok := computeNextRun(w.Schedule, now); ok {
			w.NextRun = next.Format(time.RFC3339)
		}
		w.UpdatedAt = nowISO()
		wfList = append([]*Workflow{run}, wfList...)
		toRun = append(toRun, run.ID)
		logf(`{"workflow_scheduled_spawn":%q,"run":%q,"next":%q}`, w.ID, run.ID, w.NextRun)
	}
	if len(toRun) > 0 {
		workflowSaveLocked()
	}
	wfMu.Unlock()
	for _, id := range toRun {
		select {
		case wfQueue <- id:
		default:
		}
	}
}

func runWorkflow(id string) {
	wfMu.Lock()
	var w *Workflow
	for _, x := range wfList {
		if x.ID == id {
			w = x
			break
		}
	}
	if w == nil || w.Status != "queued" {
		wfMu.Unlock()
		return
	}
	w.Status = "running"
	w.Error = ""
	w.UpdatedAt = nowISO()
	wfMu.Unlock()
	wfMu.Lock()
	workflowSaveLocked()
	wfMu.Unlock()
	logf(`{"workflow_start":%q,"title":%q,"steps":%d}`, id, w.Title, len(w.Steps))

	for {
		wfMu.Lock()
		if w.Status != "running" {
			wfMu.Unlock()
			break
		}
		i := w.Current
		if i >= len(w.Steps) {
			w.Status = "done"
			w.UpdatedAt = nowISO()
			workflowSaveLocked()
			wfMu.Unlock()
			logf(`{"workflow_done":%q}`, id)
			return
		}
		step := &w.Steps[i]
		step.Status = "running"
		step.StartedAt = nowISO()
		step.Result = ""
		step.FinishedAt = ""
		goal := w.Goal
		title := w.Title
		nudges := append([]string(nil), w.Nudges...)
		instruction := step.Instruction
		stepNo, total := i+1, len(w.Steps)
		w.UpdatedAt = nowISO()
		workflowSaveLocked()
		wfMu.Unlock()

		prompt := fmt.Sprintf("Workflow %q (step %d/%d). Goal: %s", title, stepNo, total, goal)
		if len(nudges) > 0 {
			prompt += "\nUser nudges: " + strings.Join(nudges, "; ")
		}
		prompt += "\nDo this step now using computer use; keep it brief: " + instruction
		send := func(name string, cmd any, stale ...bool) {
			_ = execCUCommand(name, cmd)
		}
		ans, _ := runComputerUseLane("workflow-"+id, prompt, send, 8)
		ans = strings.TrimSpace(ans)
		if ans == "" {
			ans = "step finished with no spoken result"
		}
		wfMu.Lock()
		step.Status = "done"
		step.Result = ans
		step.FinishedAt = nowISO()
		w.Current = i + 1
		w.UpdatedAt = nowISO()
		if wfCancel[id] {
			w.Status = "cancelled"
			delete(wfCancel, id)
		}
		workflowSaveLocked()
		logf(`{"workflow_step_done":%q,"step":%d,"total":%d,"result":%q}`, id, stepNo, total, truncRunes(ans, 160))
		wfMu.Unlock()
		time.Sleep(250 * time.Millisecond)
	}
	wfMu.Lock()
	if w.Status == "paused" || w.Status == "queued" {
		workflowSaveLocked()
	}
	wfMu.Unlock()
}

func planWorkflowSteps(goal string) []string {
	sys := "Break the user's computer-use goal into 2-5 concrete sequential steps for a single Mac agent with screen/keyboard control. Reply with JSON only: {\"steps\":[\"step 1\",\"step 2\"]}. Keep each step short and actionable. If it is already a single action, return one step."
	if raw, err := llmChat(sys, goal); err == nil {
		raw = strings.TrimSpace(raw)
		if i := strings.Index(raw, "{"); i >= 0 {
			if j := strings.LastIndex(raw, "}"); j > i {
				raw = raw[i : j+1]
			}
		}
		var parsed struct {
			Steps []string `json:"steps"`
		}
		if json.Unmarshal([]byte(raw), &parsed) == nil {
			var out []string
			for _, st := range parsed.Steps {
				if t := strings.TrimSpace(st); t != "" {
					out = append(out, t)
				}
			}
			if len(out) > 0 {
				if len(out) > 6 {
					out = out[:6]
				}
				return out
			}
		}
	}
	return []string{goal}
}

func createWorkflow(goal, title string, steps []string) Workflow {
	return createWorkflowScheduled(goal, title, steps, "")
}

func createWorkflowScheduled(goal, title string, steps []string, schedule string) Workflow {
	goal = strings.TrimSpace(goal)
	title = strings.TrimSpace(title)
	schedule = strings.TrimSpace(schedule)
	if title == "" {
		title = goal
		if len([]rune(title)) > 60 {
			title = string([]rune(title)[:60]) + "…"
		}
	}
	if len(steps) == 0 {
		steps = planWorkflowSteps(goal)
	}
	w := &Workflow{
		ID:        fmt.Sprintf("wf-%d", time.Now().UnixNano()),
		Title:     title,
		Goal:      goal,
		Status:    "queued",
		Steps:     make([]WorkflowStep, 0, len(steps)),
		CreatedAt: nowISO(),
		UpdatedAt: nowISO(),
	}
	for i, st := range steps {
		w.Steps = append(w.Steps, WorkflowStep{Index: i, Instruction: strings.TrimSpace(st), Status: "pending"})
	}
	if schedule != "" {
		if nr, ok := computeNextRun(schedule, time.Now()); ok {
			w.Schedule = schedule
			w.Status = "scheduled"
			w.NextRun = nr.Format(time.RFC3339)
		}
	}
	wfMu.Lock()
	wfList = append([]*Workflow{w}, wfList...)
	workflowSaveLocked()
	wfMu.Unlock()
	if w.Status == "queued" {
		select {
		case wfQueue <- w.ID:
		default:
		}
	}
	return *w
}

func listWorkflows() []Workflow {
	wfMu.Lock()
	defer wfMu.Unlock()
	out := make([]Workflow, 0, len(wfList))
	for _, w := range wfList {
		out = append(out, workflowSnapshotLocked(w))
	}
	return out
}

func getWorkflow(id string) (Workflow, bool) {
	wfMu.Lock()
	defer wfMu.Unlock()
	for _, w := range wfList {
		if w.ID == id {
			return workflowSnapshotLocked(w), true
		}
	}
	return Workflow{}, false
}

func controlWorkflow(id, action, text string) (Workflow, bool) {
	wfMu.Lock()
	var w *Workflow
	for _, x := range wfList {
		if x.ID == id {
			w = x
			break
		}
	}
	if w == nil {
		wfMu.Unlock()
		return Workflow{}, false
	}
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "pause":
		if w.Status == "running" || w.Status == "queued" || w.Status == "scheduled" {
			w.Status = "paused"
		}
	case "resume":
		if w.Status == "paused" && w.Schedule != "" {
			if nr, ok := computeNextRun(w.Schedule, time.Now()); ok {
				w.NextRun = nr.Format(time.RFC3339)
			}
			w.Status = "scheduled"
			w.UpdatedAt = nowISO()
			workflowSaveLocked()
			wfMu.Unlock()
			snap := workflowSnapshotLocked(w)
			return snap, true
		}
		if w.Status == "paused" || w.Status == "cancelled" || w.Status == "error" {
			if w.Status == "cancelled" || w.Status == "error" {
				// resume from the first unfinished step
				for i := range w.Steps {
					if w.Steps[i].Status == "running" {
						w.Steps[i].Status = "pending"
					}
				}
			}
			w.Error = ""
			w.Status = "queued"
			w.UpdatedAt = nowISO()
			workflowSaveLocked()
			wfMu.Unlock()
			select {
			case wfQueue <- id:
			default:
			}
			snap, _ := getWorkflow(id)
			return snap, true
		}
	case "cancel":
		if w.Status == "running" {
			wfCancel[id] = true
		}
		if w.Status != "done" {
			w.Status = "cancelled"
		}
	case "retry":
		if w.Status == "error" || w.Status == "paused" || w.Status == "cancelled" {
			for i := range w.Steps {
				if w.Steps[i].Status == "error" || w.Steps[i].Status == "running" {
					w.Steps[i].Status = "pending"
					w.Steps[i].Result = ""
					w.Current = i
					break
				}
			}
			w.Error = ""
			w.Status = "queued"
			w.UpdatedAt = nowISO()
			workflowSaveLocked()
			wfMu.Unlock()
			select {
			case wfQueue <- id:
			default:
			}
			snap, _ := getWorkflow(id)
			return snap, true
		}
	case "nudge":
		t := strings.TrimSpace(text)
		if t != "" {
			w.Nudges = append(w.Nudges, t)
			if w.Status == "done" || w.Status == "error" || w.Status == "paused" || w.Status == "cancelled" {
				w.Steps = append(w.Steps, WorkflowStep{
					Index:       len(w.Steps),
					Instruction: "Follow this new user nudge: " + t,
					Status:      "pending",
				})
				w.Error = ""
				w.Status = "queued"
				w.UpdatedAt = nowISO()
				workflowSaveLocked()
				wfMu.Unlock()
				select {
				case wfQueue <- id:
				default:
				}
				snap, _ := getWorkflow(id)
				return snap, true
			}
		}
	}
	w.UpdatedAt = nowISO()
	workflowSaveLocked()
	snap := workflowSnapshotLocked(w)
	wfMu.Unlock()
	return snap, true
}

func registerWorkflowRoutes(mux *http.ServeMux, auth func(*http.Request) bool) {
	mux.HandleFunc("/api/workflows", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, "unauthorized", 401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "workflows": listWorkflows()})
		case http.MethodPost:
			var req struct {
				Goal     string   `json:"goal"`
				Text     string   `json:"text"`
				Title    string   `json:"title"`
				Steps    []string `json:"steps"`
				Schedule string   `json:"schedule"`
			}
			if json.NewDecoder(r.Body).Decode(&req) != nil {
				http.Error(w, "bad json", 400)
				return
			}
			goal := strings.TrimSpace(req.Goal)
			if goal == "" {
				goal = strings.TrimSpace(req.Text)
			}
			if goal == "" {
				http.Error(w, "goal required", 400)
				return
			}
			wf := createWorkflowScheduled(goal, req.Title, req.Steps, req.Schedule)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "workflow": wf})
		default:
			http.Error(w, "method not allowed", 405)
		}
	})
	mux.HandleFunc("/api/workflows/", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, "unauthorized", 401)
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, "/api/workflows/")
		id, action, _ := strings.Cut(rest, "/")
		w.Header().Set("Content-Type", "application/json")
		if action == "" {
			wf, ok := getWorkflow(id)
			if !ok {
				http.Error(w, "not found", 404)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "workflow": wf})
			return
		}
		if action == "control" || action == "nudge" || action == "pause" || action == "resume" || action == "cancel" || action == "retry" {
			var req struct {
				Action string `json:"action"`
				Text   string `json:"text"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			act := req.Action
			if action != "control" {
				act = action
			}
			if act == "" {
				act = "nudge"
			}
			wf, ok := controlWorkflow(id, act, req.Text)
			if !ok {
				http.Error(w, "not found", 404)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "workflow": wf})
			return
		}
		http.Error(w, "unknown action", 404)
	})
}
