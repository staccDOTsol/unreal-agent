package lanes

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// NewServer builds the lane HTTP API + dashboard handler.
func NewServer(manager *Manager) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case r.Method == http.MethodGet && (path == "/" || path == "/index.html"):
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, dashboardHTML)
		case r.Method == http.MethodGet && (path == "/api/state" || path == "/state"):
			writeJSON(w, http.StatusOK, manager.State())
		case r.Method == http.MethodPost && path == "/api/command":
			contentType := r.Header.Get("Content-Type")
			if strings.HasPrefix(contentType, "audio/") || strings.HasPrefix(contentType, "application/octet-stream") {
				audio, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
				if err != nil || len(audio) == 0 {
					writeAPIError(w, http.StatusBadRequest, "empty_audio", "send audio bytes")
					return
				}
				transcript, err := Transcribe(r.Context(), audio, "", manager.whisperModel, manager.home)
				if err != nil {
					writeAPIError(w, http.StatusUnprocessableEntity, "transcription_failed", err.Error())
					return
				}
				command := manager.StartCommand(CommandRequest{Text: transcript})
				command.Transcript = transcript
				writeJSON(w, http.StatusAccepted, command)
				return
			}
			var request CommandRequest
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&request); err != nil {
				writeAPIError(w, http.StatusBadRequest, "invalid_json", err.Error())
				return
			}
			if strings.TrimSpace(request.Text) == "" {
				writeAPIError(w, http.StatusBadRequest, "empty_text", "text is required")
				return
			}
			command := manager.StartCommand(request)
			writeJSON(w, http.StatusAccepted, command)
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/api/command/"):
			id := strings.TrimPrefix(path, "/api/command/")
			command, ok := manager.Command(id)
			if !ok {
				writeAPIError(w, http.StatusNotFound, "command_not_found", "unknown command "+id)
				return
			}
			writeJSON(w, http.StatusOK, command)
		case r.Method == http.MethodPost && path == "/api/turn":
			var request struct {
				Prompt   string   `json:"prompt"`
				Lanes    []string `json:"lanes"`
				Display  string   `json:"display"`
				Quadrant *int     `json:"quadrant"`
				X        *int     `json:"x"`
				Y        *int     `json:"y"`
				Op       string   `json:"op"`
			}
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&request); err != nil {
				writeAPIError(w, http.StatusBadRequest, "invalid_json", err.Error())
				return
			}
			if strings.TrimSpace(request.Prompt) == "" {
				writeAPIError(w, http.StatusBadRequest, "empty_prompt", "prompt is required")
				return
			}
			// One turn names one display and one quadrant. Explicit display/quadrant
			// (or pointer position) routes to exactly one lane; explicit lanes list
			// remains supported for compatibility.
			if len(request.Lanes) == 0 {
				q := 0
				if request.Quadrant != nil {
					q = *request.Quadrant
				}
				lane, err := manager.StartRoutedTurn(strings.TrimSpace(request.Prompt), request.Display, q, request.X, request.Y, request.Op)
				if err != nil {
					writeAPIError(w, http.StatusNotFound, "lane_not_found", err.Error())
					return
				}
				writeJSON(w, http.StatusAccepted, map[string]any{"started": 1, "lane_id": lane.ID, "window_id": manager.windowID, "op": defaultOp(request.Op)})
				return
			}
			started := manager.StartBroadcastAsync(strings.TrimSpace(request.Prompt), request.Lanes, request.Op)
			writeJSON(w, http.StatusAccepted, map[string]any{"started": started, "op": defaultOp(request.Op)})
		case r.Method == http.MethodPost && strings.HasPrefix(path, "/api/lanes/"):
			rest := strings.TrimPrefix(path, "/api/lanes/")
			laneID, action, ok := strings.Cut(rest, "/")
			if !ok || action != "turn" {
				writeAPIError(w, http.StatusNotFound, "not_found", "use POST /api/lanes/{id}/turn")
				return
			}
			var request struct {
				Prompt string `json:"prompt"`
			}
			_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&request)
			if _, err := manager.Lane(laneID); err != nil {
				writeAPIError(w, http.StatusNotFound, "lane_not_found", err.Error())
				return
			}
			started := manager.BroadcastAsync(strings.TrimSpace(request.Prompt), []string{laneID})
			writeJSON(w, http.StatusAccepted, map[string]any{"started": started})
		case r.Method == http.MethodPost && strings.HasPrefix(path, "/api/screens/") && strings.HasSuffix(path, "/frame"):
			screenID := strings.TrimSuffix(strings.TrimPrefix(path, "/api/screens/"), "/frame")
			screenID = strings.TrimSuffix(screenID, "/")
			body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
			if err != nil || len(body) == 0 {
				writeAPIError(w, http.StatusBadRequest, "empty_frame", "send a PNG body")
				return
			}
			if err := manager.PushScreenFrame(screenID, body); err != nil {
				status := http.StatusBadRequest
				if strings.Contains(err.Error(), "not found") {
					status = http.StatusNotFound
				}
				writeAPIError(w, status, "frame_rejected", err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"screen_id": screenID, "ok": true})
		case r.Method == http.MethodPost && path == "/api/virtual-displays":
			var request struct {
				Count *int `json:"count"`
			}
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&request); err != nil || request.Count == nil {
				writeAPIError(w, http.StatusBadRequest, "invalid_json", `body must be {"count": N}`)
				return
			}
			if *request.Count < 0 || *request.Count > 16 {
				writeAPIError(w, http.StatusBadRequest, "bad_count", "count must be between 0 and 16")
				return
			}
			screens := manager.SetVirtualDisplays(*request.Count)
			writeJSON(w, http.StatusOK, map[string]any{"virtual_displays": manager.VirtualDisplays(), "screens": screens, "lanes": len(manager.Lanes())})
		case r.Method == http.MethodPost && path == "/api/sync":
			screens := manager.Sync()
			writeJSON(w, http.StatusOK, map[string]any{"screens": screens, "lanes": len(manager.Lanes())})
		case r.Method == http.MethodGet && path == "/api/windows":
			writeJSON(w, http.StatusOK, map[string]any{"window_id": manager.windowID, "windows": manager.WindowPlacements(manager.Screens())})
		case r.Method == http.MethodGet && path == "/api/topology":
			writeJSON(w, http.StatusOK, manager.Topology())
		case r.Method == http.MethodPost && path == "/api/pick":
			var request struct {
				Display  string `json:"display"`
				Quadrant *int   `json:"quadrant"`
				X        *int   `json:"x"`
				Y        *int   `json:"y"`
				Window   string `json:"window"`
			}
			_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&request)
			if request.Window != "" {
				lane, wp, err := manager.PickWindow(request.Window)
				if err != nil {
					writeAPIError(w, http.StatusNotFound, "window_not_found", err.Error())
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{"lane_id": lane.ID, "screen_id": lane.ScreenID, "quadrant": lane.Quadrant, "window": wp, "window_id": manager.windowID})
				return
			}
			q := 0
			if request.Quadrant != nil {
				q = *request.Quadrant
			}
			lane, err := manager.PickTurn(request.Display, q, request.X, request.Y)
			if err != nil {
				writeAPIError(w, http.StatusNotFound, "lane_not_found", err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"lane_id": lane.ID, "screen_id": lane.ScreenID, "quadrant": lane.Quadrant, "rect": lane.Rect, "window_id": manager.windowID})
		case r.Method == http.MethodPost && path == "/api/gov":
			stats := manager.PruneResources()
			manager.recordGov("manual", stats)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stats": stats})
		case r.Method == http.MethodOptions:
			w.WriteHeader(http.StatusNoContent)
		default:
			writeAPIError(w, http.StatusNotFound, "not_found", "unknown route "+path)
		}
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeAPIError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": message}})
}

// ErrServerClosed re-exports http.ErrServerClosed for callers wiring Serve.
var ErrServerClosed = errors.New("lanes server closed")

const dashboardHTML = `<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>unreal-agent lanes</title>
<style>
:root{color-scheme:dark}
*{box-sizing:border-box}
body{margin:0;font:13px/1.35 -apple-system,system-ui,sans-serif;background:#0b0d10;color:#e8eaed}
header{display:flex;gap:10px;align-items:center;padding:10px 14px;border-bottom:1px solid #1e232b;flex-wrap:wrap}
h1{font-size:14px;margin:0;letter-spacing:.02em}
.pill{font-size:11px;padding:2px 8px;border-radius:999px;background:#161b22;border:1px solid #262d38}
.pill.ok{color:#7ee787;border-color:#26512f}.pill.bad{color:#ff7b72;border-color:#5c1f1b}.pill.busy{color:#f2cc60;border-color:#574a15}
form{display:flex;gap:8px;flex:1;min-width:280px}
input[type=text]{flex:1;background:#11151b;border:1px solid #262d38;border-radius:8px;color:#e8eaed;padding:8px 10px;font-size:13px}
button{background:#2f81f7;border:0;color:#fff;font-weight:600;border-radius:8px;padding:8px 14px;cursor:pointer}
button:disabled{opacity:.5;cursor:default}
button.ghost{background:#161b22;border:1px solid #262d38;font-weight:500;padding:6px 10px}
main{padding:14px;display:flex;flex-direction:column;gap:14px}
section{background:#0f1318;border:1px solid #1e232b;border-radius:12px;padding:10px}
.screenHead{display:flex;gap:8px;align-items:center;margin-bottom:8px;font-weight:600}
.grid{display:grid;grid-template-columns:1fr 1fr;gap:8px}
.lane{background:#11161d;border:1px solid #1e232b;border-radius:10px;padding:8px;min-height:84px;display:flex;flex-direction:column;gap:4px}
.lane.busy{border-color:#574a15}.lane.error{border-color:#5c1f1b}
.laneTop{display:flex;justify-content:space-between;font-size:11px;color:#8b949e}
.laneReply{font-size:12px;color:#c9d1d9;overflow:hidden;display:-webkit-box;-webkit-line-clamp:4;-webkit-box-orient:vertical;white-space:pre-wrap}
.laneErr{font-size:11px;color:#ff7b72;overflow:hidden;-webkit-line-clamp:3;display:-webkit-box;-webkit-box-orient:vertical}
.empty{color:#8b949e;padding:8px}
</style></head>
<body>
<header>
  <h1>unreal-agent lanes</h1>
  <span id="gw" class="pill">gateway …</span>
  <span id="cap" class="pill">capture …</span>
  <span id="stats" class="pill">0 lanes</span>
  <span id="tokens" class="pill">0 tok</span>
  <form id="f"><input id="p" type="text" placeholder="Tell the picked lane what to do…" autocomplete="off"><button id="go" type="submit">Run lane</button></form>
  <button class="ghost" id="vplus">+ virtual screen</button>
  <span id="vcount" class="pill">0 virtual</span>
</header>
<main id="m"><div class="empty">loading…</div></main>
<script>
let state=null;
const $=id=>document.getElementById(id);
async function refresh(){
  try{
    const r=await fetch('/api/state'); state=await r.json();
  }catch(e){ $('gw').textContent='lanes down'; $('gw').className='pill bad'; return; }
  render();
}
function render(){
  const s=state;
  $('gw').textContent='gw '+s.gateway.replace(/^https?:\/\//,'');
  $('gw').className='pill '+(s.gateway?'ok':'bad');
  $('cap').textContent=s.capture?'capture ok':'capture blocked';
  $('cap').className='pill '+(s.capture?'ok':'bad');
  $('stats').textContent=s.lanes.length+' lanes · '+s.busy+' busy';
  let tok=0; for(const l of s.lanes) tok+=l.usage.total_tokens;
  $('tokens').textContent=tok.toLocaleString()+' tok';
  $('vcount').textContent=s.virtual_displays+' virtual';
  const m=$('m');
  if(!s.screens.length){ m.innerHTML='<div class="empty">No screens. Add a virtual screen and POST a PNG frame.</div>'; return; }
  const byScreen={}; for(const l of s.lanes){(byScreen[l.screen_id]??=[]).push(l);}
  m.innerHTML=s.screens.map(sc=>{
    const lanes=(byScreen[sc.id]||[]);
    return '<section><div class="screenHead">'+esc(sc.name)+' <span class="pill">'+sc.kind+'</span>'+
      (sc.kind==='virtual'?('<span class="pill '+(sc.has_frame?'ok':'bad')+'">'+(sc.has_frame?'frame ✓':'waiting frame')+'</span>'):'')+
      '</div><div class="grid">'+lanes.map(l=>
        '<div class="lane '+l.status+'">'+
        '<div class="laneTop"><span>'+esc(l.name)+'</span><span>'+l.turns+' turns · '+l.usage.total_tokens.toLocaleString()+' tok</span></div>'+
        (l.error?'<div class="laneErr">'+esc(l.error)+'</div>':'<div class="laneReply">'+(esc(l.reply)||'<span style="color:#484f58">idle</span>')+'</div>')+
        '</div>').join('')+
      '</div></section>';
  }).join('');
}
function esc(t){return String(t??'').replace(/[&<>"]/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'}[c]));}
$('f').addEventListener('submit',async e=>{
  e.preventDefault(); const p=$('p').value.trim(); if(!p) return;
  $('go').disabled=true;
  try{ await fetch('/api/turn',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({prompt:p})}); $('p').value=''; }
  finally{ $('go').disabled=false; }
});
$('vplus').addEventListener('click',async()=>{
  const next=(state?.virtual_displays??0)+1;
  await fetch('/api/virtual-displays',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({count:next})});
});
setInterval(refresh,700); refresh();
</script></body></html>`

func defaultOp(op string) string {
	if op == "" {
		return "look"
	}
	return op
}
