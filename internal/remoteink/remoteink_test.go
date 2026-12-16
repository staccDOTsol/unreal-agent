package remoteink

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type recordSurface struct {
	strokes []Stroke
	cleared int
}

func (r *recordSurface) Add(s Stroke) { r.strokes = append(r.strokes, s) }
func (r *recordSurface) Clear()       { r.cleared++ }

func TestDecodeAndPoints(t *testing.T) {
	s, err := Decode(strings.NewReader(`{"type":"computer.ink","tool":"pen","color":"#ff0000","size":12,"points":["10,20","30,40"]}`))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if s.Tool != "pen" || s.Color != "#ff0000" || s.Size != 12 {
		t.Fatalf("unexpected stroke: %+v", s)
	}
	pts := ParsePoints(s.Points)
	if len(pts) != 2 || pts[0].X != 10 || pts[1].Y != 40 {
		t.Fatalf("unexpected points: %+v", pts)
	}
	if _, err := Decode(strings.NewReader(`{"type":"computer.annotations.clear"}`)); err != nil {
		t.Fatalf("clear decode: %v", err)
	}
	if _, err := Decode(strings.NewReader(`{"type":"nope"}`)); err == nil {
		t.Fatal("expected unsupported type error")
	}
}

func TestServerAppliesInkAndClear(t *testing.T) {
	surface := &recordSurface{}
	srv := httptest.NewServer(NewServer(surface).Handler())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/ink", "application/json", strings.NewReader(`{"type":"computer.ink","tool":"pen","color":"red","size":6,"points":["1,2","3,4"]}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("ink post: %v %v", err, resp)
	}
	resp.Body.Close()
	if len(surface.strokes) != 1 || surface.strokes[0].Tool != "pen" {
		t.Fatalf("surface strokes: %+v", surface.strokes)
	}

	resp, err = http.Post(srv.URL+"/ink", "application/json", strings.NewReader(`{"type":"computer.annotations.clear"}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("clear post: %v", err)
	}
	resp.Body.Close()
	if surface.cleared != 1 {
		t.Fatalf("expected clear, got %d", surface.cleared)
	}

	resp, err = http.Post(srv.URL+"/ink", "application/json", strings.NewReader(`{"type":"bogus"}`))
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for bogus command, got %v %v", err, resp.StatusCode)
	}
	resp.Body.Close()
}
