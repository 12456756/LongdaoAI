import base64
import json
import re
import threading
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


TEXT_MODEL = "loadtest-text"
IMAGE_MODEL = "gpt-image-2-1k"
VIDEO_MODEL = "seedance-2.0"
PNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aF8sAAAAASUVORK5CYII="
SLOTS = threading.BoundedSemaphore(32)
VIDEO_PATH = re.compile(r"/(?:v1/)?videos/(video_mock_[a-f0-9]{32})")


def video_task(task_id, status):
    return {"id": task_id, "object": "video", "model": VIDEO_MODEL, "status": status,
            "seconds": "4", "size": "1280x720", "progress": 100 if status == "completed" else 0}


class Mock(BaseHTTPRequestHandler):
    def setup(self):
        super().setup()
        self.connection.settimeout(5)

    def send(self, status, data, media_type="application/json"):
        body = json.dumps(data).encode() if media_type == "application/json" else data
        self.send_response(status)
        self.send_header("Content-Type", media_type)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        path = self.path.split("?", 1)[0]
        if path in ("/models", "/v1/models"):
            models = (TEXT_MODEL, IMAGE_MODEL, VIDEO_MODEL)
            self.send(200, {"object": "list", "data": [
                {"id": m, "object": "model", "owned_by": "loadtest"} for m in models
            ]})
        elif path == "/fixture.png":
            self.send(200, base64.b64decode(PNG), "image/png")
        elif match := VIDEO_PATH.fullmatch(path):
            self.send(200, video_task(match[1], "completed"))
        else:
            self.send(404, {"error": {"message": "Mock route has no fixture"}})

    def do_POST(self):
        if not SLOTS.acquire(blocking=False):
            self.send(429, {"error": {"message": "Mock upstream is at capacity"}})
            return
        try:
            self.post_fixture()
        finally:
            SLOTS.release()

    def post_fixture(self):
        size = int(self.headers.get("Content-Length", "0"))
        if size < 0 or size > 12 * 1024 * 1024:
            self.send(413, {"error": {"message": "Mock request exceeds 12 MiB"}})
            return
        content = self.rfile.read(size)
        path = self.path.split("?", 1)[0]
        if path.endswith(("/images/generations", "/images/edits")):
            self.send(200, {"created": 0, "data": [{"b64_json": PNG}]})
            return
        if path.endswith("/balance-events"):
            self.send(200, {"received": True})
            return
        try:
            request = json.loads(content)
        except ValueError:
            self.send(400, {"error": {"message": "Mock expected JSON"}})
            return
        model = request.get("model", TEXT_MODEL)
        if path.endswith("/responses"):
            response = {
                "id": f"resp_mock_{uuid.uuid4().hex}", "object": "response", "created_at": 0,
                "model": model, "status": "completed",
                "output": [{"id": "msg_mock", "type": "message", "role": "assistant",
                            "status": "completed", "content": [{"type": "output_text", "text": "ok", "annotations": []}]}],
                "usage": {"input_tokens": 100, "output_tokens": 50, "total_tokens": 150},
            }
            if request.get("stream"):
                events = (
                    ("response.output_text.delta", {"output_index": 0, "content_index": 0, "delta": "ok"}),
                    ("response.completed", {"response": response}),
                )
                data = "".join(f"event: {kind}\ndata: {json.dumps(dict(event, type=kind))}\n\n" for kind, event in events)
                self.send(200, data.encode(), "text/event-stream")
            else:
                self.send(200, response)
        elif path.endswith("/chat/completions"):
            self.send(200, {
                "id": f"chatcmpl_mock_{uuid.uuid4().hex}", "object": "chat.completion", "created": 0,
                "model": model, "choices": [{"index": 0, "message": {"role": "assistant", "content": "ok"},
                                             "finish_reason": "stop"}],
                "usage": {"prompt_tokens": 100, "completion_tokens": 50, "total_tokens": 150},
            })
        elif path in ("/videos", "/v1/videos"):
            self.send(200, video_task(f"video_mock_{uuid.uuid4().hex}", "queued"))
        else:
            self.send(404, {"error": {"message": "Mock route has no fixture"}})

    def log_message(self, fmt, *args):
        pass


ThreadingHTTPServer(("172.30.83.1", 18084), Mock).serve_forever()
