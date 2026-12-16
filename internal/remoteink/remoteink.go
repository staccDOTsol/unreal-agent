// Package remoteink is the receiving end of divebar's remote ink mirroring.
//
// The engine on the host Mac forwards the same `computer.ink` and
// `computer.annotations.clear` commands it applies locally to every configured
// remote Mac, by POSTing them to a loopback HTTP server (default
// 127.0.0.1:8791/ink) started by `divebar remoteink`. The overlay draws the
// strokes on a click-through transparent window covering every display.
package remoteink

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// pictureWidth/pictureHeight are the Skydive picture coordinates the engine's
// ink points live in; the overlay scales them onto the window.
const (
	pictureWidth  = 1024.0
	pictureHeight = 660.0
	maxStrokes    = 60
)

// DefaultStorePath is where mirrored strokes are persisted for inspection
// (`grep "UAT OK" ~/.unreal-agent/ink.json`), matching the original ink_server.
func DefaultStorePath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".unreal-agent", "ink.json")
}

// Stroke is one mirrored annotation command as sent by cmd/skyengine.
type Stroke struct {
	Type   string   `json:"type"`             // computer.ink | computer.annotations.clear
	Tool   string   `json:"tool,omitempty"`   // pen | eraser | text1 | ...
	Color  string   `json:"color,omitempty"`  // #RRGGBB or name
	Size   float64  `json:"size,omitempty"`   // stroke width / font size
	Points []string `json:"points,omitempty"` // "x,y" pairs in screen coordinates
	Text   string   `json:"text,omitempty"`   // for text1
}

// ParsedPoint is a decoded "x,y" pair.
type ParsedPoint struct {
	X float64
	Y float64
}

// ParsePoints converts the wire "x,y" strings into coordinates.
func ParsePoints(points []string) []ParsedPoint {
	out := make([]ParsedPoint, 0, len(points))
	for _, p := range points {
		parts := strings.SplitN(strings.TrimSpace(p), ",", 2)
		if len(parts) != 2 {
			continue
		}
		x, err1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
		y, err2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
		if err1 != nil || err2 != nil {
			continue
		}
		out = append(out, ParsedPoint{X: x, Y: y})
	}
	return out
}

// Decode reads one mirrored annotation command from JSON.
func Decode(r io.Reader) (Stroke, error) {
	var s Stroke
	if err := json.NewDecoder(io.LimitReader(r, 1<<20)).Decode(&s); err != nil {
		return s, err
	}
	switch s.Type {
	case "computer.ink", "computer.annotations.clear":
	default:
		return s, fmt.Errorf("unsupported command type %q", s.Type)
	}
	return s, nil
}

// Surface is the drawing backend an overlay provides.
type Surface interface {
	Add(stroke Stroke)
	Clear()
}

// Server keeps the mirrored annotation state and applies it to the surface.
type Server struct {
	mu        sync.Mutex
	surface   Surface
	storePath string
	strokes   []Stroke
	lastTool  string
}

// NewServer wires a Surface (may be nil for headless testing) and persists
// strokes to the default store path.
func NewServer(surface Surface) *Server { return NewServerWithStore(surface, DefaultStorePath()) }

// NewServerWithStore wires a Surface with an explicit persistence path
// ("" disables persistence).
func NewServerWithStore(surface Surface, storePath string) *Server {
	s := &Server{surface: surface, storePath: storePath}
	if storePath != "" {
		if err := os.MkdirAll(filepath.Dir(storePath), 0o755); err == nil {
			if _, err := os.Stat(storePath); os.IsNotExist(err) {
				_ = writeStrokes(storePath, nil)
			}
		}
	}
	return s
}

// appendHistory logs every mirrored stroke to <store dir>/ink-history.jsonl so
// mirroring can be verified after the screen has been undrawn.
func appendHistory(storePath string, stroke Stroke) {
	if storePath == "" {
		return
	}
	line, err := json.Marshal(stroke)
	if err != nil {
		return
	}
	hist := filepath.Join(filepath.Dir(storePath), "ink-history.jsonl")
	f, err := os.OpenFile(hist, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

func writeStrokes(path string, strokes []Stroke) error {
	if path == "" {
		return nil
	}
	if strokes == nil {
		strokes = []Stroke{}
	}
	data, err := json.Marshal(strokes)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "ink-*.json")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	return os.Rename(name, path)
}

// Handler is the HTTP API: POST /ink and GET /health.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/ink", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		stroke, err := Decode(r.Body)
		if err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadRequest)
			return
		}
		s.apply(stroke)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"ok":true,"strokes":%d,"tool":%q}`+"\n", s.Count(), stroke.Tool)
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		n := len(s.strokes)
		last := s.lastTool
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"ok":true,"service":"remoteink","strokes":%d,"last_tool":%q,"overlay":%t}`+"\n", n, last, s.surface != nil)
	})
	return mux
}

func (s *Server) apply(stroke Stroke) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if stroke.Type == "computer.annotations.clear" {
		s.strokes = nil
		_ = writeStrokes(s.storePath, nil)
		if s.surface != nil {
			s.surface.Clear()
		}
		return
	}
	s.strokes = append(s.strokes, stroke)
	if len(s.strokes) > maxStrokes {
		s.strokes = s.strokes[len(s.strokes)-maxStrokes:]
	}
	s.lastTool = stroke.Tool
	_ = writeStrokes(s.storePath, s.strokes)
	appendHistory(s.storePath, stroke)
	if s.surface != nil {
		s.surface.Add(stroke)
	}
}

// ClearAll drops every stroke on the surface and in the store.
func (s *Server) ClearAll() { s.apply(Stroke{Type: "computer.annotations.clear"}) }

// Count is the number of strokes mirrored since the last clear.
func (s *Server) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.strokes)
}

// Serve runs the mirrored ink API on listen using the given server.
func Serve(listen string, server *Server) error {
	httpServer := &http.Server{Addr: listen, Handler: server.Handler()}
	return httpServer.ListenAndServe()
}

// Listen serves the mirrored ink API on listen (e.g. 127.0.0.1:8791).
func Listen(listen string, surface Surface) error {
	return Serve(listen, NewServer(surface))
}
