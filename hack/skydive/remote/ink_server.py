#!/usr/bin/env python3
import http.server, json, os, socketserver, tempfile
INK = os.path.expanduser("~/.unreal-agent/ink.json")
os.makedirs(os.path.dirname(INK), exist_ok=True)
if not os.path.exists(INK):
    open(INK, "w").write("[]")
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def _json(self, code, obj):
        data = json.dumps(obj).encode()
        self.send_response(code); self.send_header("Content-Type", "application/json"); self.send_header("Content-Length", str(len(data))); self.end_headers(); self.wfile.write(data)
    def do_GET(self):
        if self.path.startswith("/health"):
            try: n = len(json.load(open(INK)))
            except Exception: n = 0
            return self._json(200, {"ok": True, "strokes": n})
        self._json(404, {"ok": False})
    def do_POST(self):
        n = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(n) if n else b"{}"
        if self.path.startswith("/clear"):
            open(INK, "w").write("[]")
            return self._json(200, {"ok": True, "cleared": True})
        if self.path.startswith("/ink"):
            try: obj = json.loads(body)
            except Exception: return self._json(400, {"ok": False})
            if obj.get("type") == "computer.annotations.clear": 
                open(INK, "w").write("[]"); return self._json(200, {"ok": True, "cleared": True})
            if obj.get("type") == "computer.ink":
                try: arr = json.load(open(INK))
                except Exception: arr = []
                arr.append(obj); arr = arr[-60:]
                fd, tmp = tempfile.mkstemp(dir=os.path.dirname(INK)); os.write(fd, json.dumps(arr).encode()); os.close(fd); os.replace(tmp, INK)
                return self._json(200, {"ok": True, "strokes": len(arr)})
            return self._json(400, {"ok": False, "err": "not ink"})
        self._json(404, {"ok": False})
class S(socketserver.ThreadingMixIn, http.server.HTTPServer):
    allow_reuse_address = True
S(("127.0.0.1", 8791), H).serve_forever()
