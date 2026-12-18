package lanes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Assignment is one lane instruction produced by the coordinator.
type Assignment struct {
	LaneID      string `json:"lane_id"`
	Instruction string `json:"instruction"`
}

// Command is one coord'ed swarm run: input (text or transcript) -> plan ->
// concurrent lane work -> synthesized answer, optionally over several rounds.
type Command struct {
	ID          string       `json:"id"`
	Input       string       `json:"input"`
	Transcript  string       `json:"transcript,omitempty"`
	Answer      string       `json:"answer"`
	Status      string       `json:"status"` // planning | running | synthesizing | done | error
	Error       string       `json:"error,omitempty"`
	Assignments []Assignment `json:"assignments"`
	Results     []TurnResult `json:"results"`
	Rounds      int          `json:"rounds"`
	Usage       Usage        `json:"usage"`
	StartedAt   time.Time    `json:"started_at"`
	FinishedAt  time.Time    `json:"finished_at,omitempty"`
}

// CommandRequest is the API payload for starting a coordinated run.
type CommandRequest struct {
	Text      string `json:"text"`
	MaxRounds int    `json:"max_rounds"`
	Speak     bool   `json:"speak"`
}

// StartCommand launches a coordinated command asynchronously and returns its
// initial snapshot.
func (manager *Manager) StartCommand(request CommandRequest) Command {
	request.Text = strings.TrimSpace(request.Text)
	command := &Command{
		ID: newCommandID(), Input: request.Text, Status: "planning",
		StartedAt: time.Now(),
	}
	manager.commandsMu.Lock()
	if manager.commands == nil {
		manager.commands = map[string]*Command{}
	}
	manager.commands[command.ID] = command
	manager.latestCommand = command.ID
	manager.commandsMu.Unlock()
	go manager.runCommand(command, request)
	return *command
}

func newCommandID() string {
	return fmt.Sprintf("cmd-%d", time.Now().UnixNano())
}

// Command returns a snapshot of one coordinated command.
func (manager *Manager) Command(id string) (Command, bool) {
	manager.commandsMu.Lock()
	defer manager.commandsMu.Unlock()
	command, ok := manager.commands[id]
	if !ok {
		return Command{}, false
	}
	return command.snapshot(), true
}

// LatestCommand returns the newest coordinated command, if any.
func (manager *Manager) LatestCommand() *Command {
	manager.commandsMu.Lock()
	defer manager.commandsMu.Unlock()
	if manager.latestCommand == "" {
		return nil
	}
	command, ok := manager.commands[manager.latestCommand]
	if !ok {
		return nil
	}
	snapshot := command.snapshot()
	return &snapshot
}

func (command *Command) snapshot() Command {
	clone := *command
	clone.Assignments = append([]Assignment(nil), command.Assignments...)
	clone.Results = append([]TurnResult(nil), command.Results...)
	return clone
}

func (manager *Manager) runCommand(command *Command, request CommandRequest) {
	background := context.Background()
	rounds := request.MaxRounds
	if rounds <= 0 {
		rounds = 1
	}
	goal := strings.TrimSpace(request.Text)
	if goal == "" {
		manager.finishCommand(command, "error", "empty input", Usage{})
		return
	}
	var total Usage
	answer := ""
	for round := 1; round <= rounds; round++ {
		assignments, usage, err := manager.planGoal(background, goal, round)
		addUsage(&total, usage)
		if err != nil {
			manager.finishCommand(command, "error", err.Error(), total)
			return
		}
		if len(assignments) == 0 {
			break
		}
		manager.commandsMu.Lock()
		command.Assignments = assignments
		command.Status = "running"
		manager.commandsMu.Unlock()

		results := manager.runAssignments(background, assignments)
		for _, result := range results {
			addUsage(&total, result.Usage)
		}
		manager.commandsMu.Lock()
		command.Results = results
		command.Rounds = round
		command.Status = "synthesizing"
		manager.commandsMu.Unlock()

		answer, usage, err = manager.synthesize(background, goal, results, round < rounds)
		addUsage(&total, usage)
		if err != nil {
			manager.finishCommand(command, "error", err.Error(), total)
			return
		}
	}
	manager.finishCommand(command, "done", answer, total)
	if request.Speak {
		speakLocal(answer)
	}
}

func (manager *Manager) finishCommand(command *Command, status, answer string, usage Usage) {
	manager.commandsMu.Lock()
	if status == "done" {
		command.Answer = answer
		command.Status = "done"
	} else if command.Status != "done" {
		command.Status = status
		if status == "error" {
			command.Error = answer
		} else {
			command.Answer = answer
		}
	}
	if status == "done" {
		command.Error = ""
	}
	command.Usage = usage
	command.FinishedAt = time.Now()
	manager.commandsMu.Unlock()
}

func addUsage(total *Usage, usage Usage) {
	total.InputTokens += usage.InputTokens
	total.OutputTokens += usage.OutputTokens
	total.TotalTokens += usage.TotalTokens
}

func (manager *Manager) runAssignments(ctx context.Context, assignments []Assignment) []TurnResult {
	results := make([]TurnResult, len(assignments))
	done := make(chan struct{})
	for i, assignment := range assignments {
		go func(index int, item Assignment) {
			results[index] = manager.Turn(ctx, item.LaneID, item.Instruction)
			done <- struct{}{}
		}(i, assignment)
	}
	for range assignments {
		<-done
	}
	return results
}

// planGoal asks the coordinator model to split the goal across the current
// lanes and returns JSON assignments.
func (manager *Manager) planGoal(ctx context.Context, goal string, round int) ([]Assignment, Usage, error) {
	lanes := manager.Lanes()
	var inventory strings.Builder
	for _, lane := range lanes {
		fmt.Fprintf(&inventory, "- %s: %s (screen %s, quadrant %d)\n", lane.ID, lane.Name, lane.ScreenID, lane.Quadrant)
	}
	system := `You coordinate a swarm of screen-quadrant computer-use lanes. Each lane only sees its own quadrant of one screen.
Reply with JSON only, no prose:
{"assignments":[{"lane_id":"<lane id>","instruction":"<one concrete instruction for that lane>"}]}
Pick only the lanes that matter for the goal. If the goal applies to every screen, include every lane. Keep instructions short and concrete.`
	user := fmt.Sprintf("Goal (round %d): %s\n\nAvailable lanes:\n%s", round, goal, inventory.String())
	reply, usage, err := manager.callGateway(ctx, "", []chatMessage{
		{Role: "system", Content: system},
		{Role: "user", Content: user},
	})
	if err != nil {
		return nil, usage, err
	}
	return parseAssignments(reply, lanes), usage, nil
}

func parseAssignments(reply string, lanes []Lane) []Assignment {
	var decoded struct {
		Assignments []struct {
			LaneID      string `json:"lane_id"`
			Lane        string `json:"lane"`
			Instruction string `json:"instruction"`
		} `json:"assignments"`
	}
	if err := json.Unmarshal([]byte(extractJSON(reply)), &decoded); err != nil {
		return nil
	}
	valid := map[string]bool{}
	for _, lane := range lanes {
		valid[lane.ID] = true
	}
	out := make([]Assignment, 0, len(decoded.Assignments))
	for _, item := range decoded.Assignments {
		laneID := item.LaneID
		if laneID == "" {
			laneID = item.Lane
		}
		if !valid[laneID] || strings.TrimSpace(item.Instruction) == "" {
			continue
		}
		out = append(out, Assignment{LaneID: laneID, Instruction: strings.TrimSpace(item.Instruction)})
	}
	return out
}

// synthesize turns lane results into the final answer for the user.
func (manager *Manager) synthesize(ctx context.Context, goal string, results []TurnResult, allowFollowup bool) (string, Usage, error) {
	var reports strings.Builder
	for _, result := range results {
		line := result.Reply
		if result.Error != "" {
			line = "ERROR: " + result.Error
		}
		fmt.Fprintf(&reports, "- %s: %s\n", result.LaneID, strings.TrimSpace(line))
	}
	system := "You coordinate a swarm of screen lanes. Given the goal and each lane's report, answer the user in at most 100 words. Reply with JSON only: {\"answer\":\"...\"}."
	if allowFollowup {
		system = "You coordinate a swarm of screen lanes. Given the goal and each lane's report, either finish with an answer or request one more round on specific lanes. Reply with JSON only: {\"answer\":\"...\",\"followups\":[{\"lane_id\":\"...\",\"instruction\":\"...\"}]}."
	}
	user := fmt.Sprintf("Goal: %s\nLane reports:\n%s", goal, reports.String())
	reply, usage, err := manager.callGateway(ctx, "", []chatMessage{
		{Role: "system", Content: system},
		{Role: "user", Content: user},
	})
	if err != nil {
		return "", usage, err
	}
	var decoded struct {
		Answer string `json:"answer"`
	}
	if err := json.Unmarshal([]byte(extractJSON(reply)), &decoded); err == nil && strings.TrimSpace(decoded.Answer) != "" {
		return strings.TrimSpace(decoded.Answer), usage, nil
	}
	return strings.TrimSpace(reply), usage, nil
}

func extractJSON(text string) string {
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "```") {
		if index := strings.Index(trimmed, "\n"); index >= 0 {
			trimmed = trimmed[index+1:]
		}
		if index := strings.LastIndex(trimmed, "```"); index >= 0 {
			trimmed = trimmed[:index]
		}
	}
	start := strings.Index(trimmed, "{")
	end := strings.LastIndex(trimmed, "}")
	if start >= 0 && end > start {
		return trimmed[start : end+1]
	}
	return trimmed
}

// Transcribe turns recorded audio into text with local whisper.cpp. It needs
// whisper-cli on PATH and a ggml model (settings.WhisperModel or the local
// fullstacc-factory models). ffmpeg converts any input to 16 kHz mono wav.
func Transcribe(ctx context.Context, audio []byte, filename, modelPath string, home string) (string, error) {
	if len(audio) == 0 {
		return "", errors.New("empty audio")
	}
	whisper, err := exec.LookPath("whisper-cli")
	if err != nil {
		return "", errors.New("whisper-cli not found on PATH (brew install whisper-cpp)")
	}
	model := resolveWhisperModel(modelPath, home)
	if model == "" {
		return "", errors.New("no whisper model found: set whisper_model in config or put a ggml model in ~/fullstacc-factory/models")
	}
	dir, err := os.MkdirTemp("", "divebar-audio-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	ext := ".wav"
	if filename != "" {
		if dot := strings.LastIndex(filename, "."); dot >= 0 {
			ext = filename[dot:]
		}
	}
	input := filepath.Join(dir, "input"+ext)
	if err := os.WriteFile(input, audio, 0o600); err != nil {
		return "", err
	}
	wav := filepath.Join(dir, "audio.wav")
	if ffmpeg, err := exec.LookPath("ffmpeg"); err == nil {
		cmd := exec.CommandContext(ctx, ffmpeg, "-y", "-loglevel", "error", "-i", input, "-ar", "16000", "-ac", "1", "-c:a", "pcm_s16le", wav)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("ffmpeg: %v: %s", err, strings.TrimSpace(string(out)))
		}
	} else if strings.EqualFold(ext, ".wav") {
		wav = input
	} else {
		return "", errors.New("ffmpeg not found; upload a .wav file or install ffmpeg")
	}
	cmd := exec.CommandContext(ctx, whisper, "-m", model, "-f", wav, "-nt", "-np")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("whisper-cli: %w", err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func resolveWhisperModel(modelPath, home string) string {
	if strings.HasPrefix(modelPath, "~/") && home != "" {
		modelPath = filepath.Join(home, strings.TrimPrefix(modelPath, "~/"))
	}
	candidates := []string{modelPath}
	if home != "" {
		candidates = append(candidates,
			filepath.Join(home, "fullstacc-factory", "models", "ggml-large-v3-turbo-q5_0.bin"),
			filepath.Join(home, "fullstacc-factory", "models", "ggml-small.en.bin"),
			filepath.Join(home, ".cache", "whisper", "ggml-base.en.bin"),
		)
	}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

func speakLocal(text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	if say, err := exec.LookPath("say"); err == nil {
		_ = exec.Command(say, text).Start()
	}
}
