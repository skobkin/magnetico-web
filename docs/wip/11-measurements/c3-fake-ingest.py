import http.server, json, sys, threading
counts = {}
class H(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        n = int(self.headers.get('Content-Length', 0)); self.rfile.read(n)
        counts[self.path] = counts.get(self.path, 0) + 1
        body = b'{"result":"stored"}' if self.path.endswith('/telemetry') else b'{"accepted":0}'
        self.send_response(202); self.send_header('Content-Type','application/json'); self.send_header('Content-Length', str(len(body))); self.end_headers(); self.wfile.write(body)
    def log_message(self, *a): pass
srv = http.server.ThreadingHTTPServer(('127.0.0.1', int(sys.argv[1])), H)
threading.Thread(target=srv.serve_forever, daemon=True).start()
import signal, time
done = threading.Event()
signal.signal(signal.SIGTERM, lambda *a: done.set())
while not done.wait(1): pass
print(json.dumps(counts), file=sys.stderr)
