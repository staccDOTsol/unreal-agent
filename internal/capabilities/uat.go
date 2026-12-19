package capabilities

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const uatPolicyHint = "uat-workflow-policy: every Cairn project requires (1) a user-acceptance UAT that exercises the deliverable end-to-end with concrete command/output evidence, expected vs actual, pass/fail and gaps, and (2) an adversarial UAT that tries to falsify claims, break edge cases, check privacy/security/regressions and publishes a miss list. No pass claim without evidence; no hand-waving."

// EnsureUATWorkflow queues a UAT and an adversarial UAT workflow on a Cairn
// project as part of launching it. Idempotent: safe to call on every launch or
// re-sync.
func EnsureUATWorkflow(baseURL, projectID, title string) error {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = "http://127.0.0.1:8099"
	}
	if projectID == "" {
		return fmt.Errorf("uat workflow: empty project id")
	}
	if strings.TrimSpace(title) == "" {
		title = projectID
	}
	client := &http.Client{Timeout: 12 * time.Second}
	var detail struct {
		Hints []struct {
			Content string `json:"content"`
		} `json:"hints"`
		Intents []struct {
			Description string `json:"description"`
		} `json:"intents"`
	}
	resp, err := client.Get(baseURL + "/projects/" + projectID)
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("GET project %s: %s %s", projectID, resp.Status, strings.TrimSpace(string(body[:minInt(len(body), 200)])))
	}
	if err := json.Unmarshal(body, &detail); err != nil {
		return err
	}
	postJSON := func(path string, payload any) error {
		b, _ := json.Marshal(payload)
		r, err := client.Post(baseURL+path, "application/json", bytes.NewReader(b))
		if err != nil {
			return err
		}
		defer r.Body.Close()
		if r.StatusCode >= 300 {
			msg, _ := io.ReadAll(io.LimitReader(r.Body, 512))
			return fmt.Errorf("POST %s: %s %s", path, r.Status, strings.TrimSpace(string(msg)))
		}
		return nil
	}
	hasHint := false
	for _, h := range detail.Hints {
		if strings.Contains(h.Content, "uat-workflow-policy:") {
			hasHint = true
			break
		}
	}
	if !hasHint {
		if err := postJSON("/projects/"+projectID+"/hints", map[string]any{"content": uatPolicyHint, "creator": "capability-router"}); err != nil {
			return err
		}
	}
	hasIntent := func(prefix string) bool {
		for _, in := range detail.Intents {
			if strings.HasPrefix(in.Description, prefix) {
				return true
			}
		}
		return false
	}
	uatKey := "uat:" + projectID + ":"
	advKey := "adversarial-uat:" + projectID + ":"
	if !hasIntent(uatKey) {
		desc := fmt.Sprintf("%s UAT for '%s': run the end-to-end user acceptance workflow against the current deliverable. Capture exact commands, outputs, expected vs actual, pass/fail per requirement, and unresolved gaps. Do not claim pass without evidence.", uatKey, title)
		if err := postJSON("/projects/"+projectID+"/intents", map[string]any{"from": []string{"origin"}, "description": desc, "creator": "capability-router"}); err != nil {
			return err
		}
	}
	if !hasIntent(advKey) {
		desc := fmt.Sprintf("%s Adversarial UAT for '%s': attack the current deliverable and its claims. Test falsification, edge cases, failure modes, privacy/security, stale or self-referential claims, and regressions. Every finding needs a repro or concrete evidence; publish a miss list and next fixes.", advKey, title)
		if err := postJSON("/projects/"+projectID+"/intents", map[string]any{"from": []string{"origin"}, "description": desc, "creator": "capability-router"}); err != nil {
			return err
		}
	}
	return nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
