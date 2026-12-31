"""Closure adapter (STAGED PROPOSAL — not wired into the repo).
Derived from the ClosureMap for: ntm spawn delivers startup prompts to a running agent
and reports whether each pane's agent started.
Pin: 70cbb828df3b10af5049df927a2ad43e6f2deb51.
Promote into /home/maceo/Dev/ntm and complete each TODO(promote) before use.
Speaks the 7-op contract apps/closure-oracle already talks to (mock_adapter.py).
"""
import http.server, json, sys
ASYNC_EDGES = ["pane->prompt"]                     # SendKeys -> prompt goroutine
CONNECTOR = {e: True for e in ASYNC_EDGES}
SINK = []                                          # Phase-0 /seed_sink target

def handle(op, p):
    if op == "/reset":        SINK.clear(); CONNECTOR.update({e: True for e in ASYNC_EDGES}); return {"ok": True}
    if op == "/set_connector": CONNECTOR[p["edge"]] = p["enabled"]; return {"ok": True}
    if op == "/seed_sink":     SINK.append(p["value"]); return {"ok": True}
    if op == "/seed":
        # TODO(promote): seed AgentConfig with p["data"]  (internal/config, used at internal/cli/spawn.go:2355-2357)
        return {"ok": True}
    if op == "/trigger":
        # TODO(promote): call spawnSessionLogic(p["args"])  (internal/cli/spawn.go:1552)
        return {"ok": True}
    if op == "/drive":
        if not CONNECTOR.get(p["edge"], True): return {"ok": True}  # oracle disabled = red-at-seam
        # TODO(promote): waitForSpawnSetupCompletion()  (internal/cli/spawn.go:3019)
        return {"ok": True}
    if op == "/observe":
        # TODO(promote): return json.dumps(tmux.GetPanes(session))  (internal/tmux, read at internal/cli/spawn.go:2658)
        return {"ok": True, "value": json.dumps(SINK)}
    return {"ok": False, "error": "unknown op"}

class Hn(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        n = int(self.headers.get("Content-Length", 0))
        out = json.dumps(handle(self.path, json.loads(self.rfile.read(n) or "{}"))).encode()
        self.send_response(200); self.send_header("Content-Length", str(len(out))); self.end_headers(); self.wfile.write(out)
    def log_message(self, *a): pass
http.server.HTTPServer(("127.0.0.1", int(sys.argv[1])), Hn).serve_forever()
