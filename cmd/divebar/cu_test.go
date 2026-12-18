package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCUCommandsBuildExpectedShorthand(t *testing.T) {
	var got []map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/act" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		got = append(got, body)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer ts.Close()
	t.Setenv("SKY_ADMIN_URL", ts.URL)
	home := t.TempDir()
	cases := []struct {
		args []string
		want map[string]any
	}{
		{[]string{"move", "10", "20"}, map[string]any{"tool": "move", "x": float64(10), "y": float64(20)}},
		{[]string{"move", "10", "-5", "--relative"}, map[string]any{"tool": "move", "x": float64(10), "y": float64(-5), "relative": true}},
		{[]string{"hotkey", "spotlight"}, map[string]any{"tool": "hotkey", "key": "spotlight"}},
		{[]string{"polyline", "1,1", "2,2", "3,3", "red"}, map[string]any{"tool": "polyline", "color": "red"}},
		{[]string{"canvas", "c1", "Scratch", "pad"}, map[string]any{"tool": "canvas", "canvas_id": "c1", "title": "Scratch pad"}},
		{[]string{"angle", "45"}, map[string]any{"tool": "angle", "degrees": float64(45)}},
		{[]string{"task", "dismiss", "7"}, map[string]any{"tool": "task.dismiss", "task_id": float64(7)}},
	}
	for _, c := range cases {
		var out, errOut bytes.Buffer
		if code := cuCommand(home, c.args, &out, &errOut); code != 0 {
			t.Fatalf("%v exited %d stderr=%s", c.args, code, errOut.String())
		}
	}
	if len(got) != len(cases) {
		t.Fatalf("got %d requests, want %d", len(got), len(cases))
	}
	for i, c := range cases {
		for k, v := range c.want {
			if got[i][k] != v {
				t.Errorf("case %v field %s = %#v, want %#v (full=%#v)", c.args, k, got[i][k], v, got[i])
			}
		}
	}
	if pts, ok := got[3]["points"].([]any); !ok || len(pts) != 3 {
		t.Errorf("polyline points = %#v", got[3]["points"])
	}
}
