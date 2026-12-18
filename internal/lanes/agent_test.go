package lanes

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestLaneAgentLoopExecutesToolAndPersistsContext(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	turnCalls := 0
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, string(body))
		turnCalls++
		n := turnCalls
		mu.Unlock()
		content := "ok"
		switch n {
		case 1:
			content = `{"tool":"click","x":100,"y":100}`
		case 2:
			content = `{"tool":"done","answer":"clicked the lane"}`
		default:
			content = `second answer`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": content}}},
		})
	}))
	defer gateway.Close()

	var actBody map[string]any
	actServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if cmd, ok := payload["command"].(map[string]any); ok {
			actBody = cmd
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer actServer.Close()
	t.Setenv("SKY_CU_ACT_URL", actServer.URL)

	m := newTestManager(t, 4, 0, gateway.URL+"/v1")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res := m.Turn(ctx, "display-1-q1", "click the button")
	if res.Error != "" || res.Reply != "clicked the lane" {
		t.Fatalf("turn result = %+v", res)
	}
	if actBody == nil || actBody["type"] != "computer.click" || actBody["x"] != float64(614) || actBody["y"] != float64(132) {
		t.Fatalf("mapped act command = %+v", actBody)
	}
	lane, err := m.Lane("display-1-q1")
	if err != nil || lane.Turns != 1 || lane.Reply != "clicked the lane" {
		t.Fatalf("lane after turn = %+v", lane)
	}
	// Second turn on the same lane must carry the lane's persistent context.
	res2 := m.Turn(ctx, "display-1-q1", "what did you do?")
	if res2.Error != "" || res2.Reply != "second answer" {
		t.Fatalf("second turn = %+v", res2)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 3 {
		t.Fatalf("gateway requests = %d, want 3", len(requests))
	}
	if !contains(requests[2], "clicked the lane") || !contains(requests[2], "click the button") {
		t.Fatalf("second turn did not include lane history: %s", requests[2])
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
