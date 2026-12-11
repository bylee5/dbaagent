# repo-proxy.py : lab.sh 의 DB 컨테이너에서 127.0.0.1:8080 → http://repo:8080 (ctl 의 yum 저장소).
# agent 는 루프백이 아닌 http 저장소를 거부하므로 (repo_base_url must be https) 실습 환경은 이렇게 연결한다.
import http.server
import shutil
import urllib.error
import urllib.request

UPSTREAM = "http://repo:8080"


class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.forward(False)

    def do_HEAD(self):
        self.forward(True)

    def forward(self, head):
        req = urllib.request.Request(UPSTREAM + self.path, method="HEAD" if head else "GET")
        try:
            resp = urllib.request.urlopen(req, timeout=120)
            code = resp.status
        except urllib.error.HTTPError as e:
            resp, code = e, e.code
        except OSError:
            self.send_error(502)
            return
        self.send_response(code)
        for k, v in resp.headers.items():
            if k.lower() in ("content-type", "content-length", "last-modified"):
                self.send_header(k, v)
        self.end_headers()
        if not head:
            shutil.copyfileobj(resp, self.wfile)

    def log_message(self, *args):
        pass


http.server.ThreadingHTTPServer(("127.0.0.1", 8080), Handler).serve_forever()
