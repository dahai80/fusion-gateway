import argparse
import json
import logging
import subprocess
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


FIXTURE = "fusion-gateway-investigation-e2e"


class FixtureState:
    def __init__(self):
        self.lock = threading.Lock()
        self.dispatches = 0


class FixtureHandler(BaseHTTPRequestHandler):
    server_version = "FusionGatewayFixture/1.0"

    def log_message(self, fmt, *args):
        logging.info("fake upstream " + fmt, *args)

    def send_json(self, status, payload, request_id=None):
        body = json.dumps(payload, separators=(",", ":")).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        if request_id:
            self.send_header("X-Request-ID", request_id)
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path == "/fixture":
            with self.server.state.lock:
                count = self.server.state.dispatches
            self.send_json(200, {"fixture": FIXTURE, "count": count})
            return
        if self.path in ("/health", "/readyz"):
            self.send_json(200, {
                "status": "ok",
                "ready": True,
                "model_loaded": True,
                "loaded_models": ["fixture-model"],
            })
            return
        if self.path == "/v1/models":
            self.send_json(200, {"object": "list", "data": [{"id": "fixture-model", "object": "model"}]})
            return
        self.send_json(404, {"error": "unknown fixture endpoint"})

    def do_POST(self):
        if self.path != "/v1/chat/completions":
            self.send_json(404, {"error": "unknown fixture endpoint"})
            return
        length = int(self.headers.get("Content-Length", "0"))
        if length > 1024 * 1024:
            self.send_json(413, {"error": "fixture request too large"})
            return
        try:
            payload = json.loads(self.rfile.read(length))
        except (ValueError, UnicodeDecodeError):
            self.send_json(400, {"error": "invalid fixture JSON"})
            return
        with self.server.state.lock:
            self.server.state.dispatches += 1
            count = self.server.state.dispatches
        forbidden = {"api_key", "apiKey", "authorization", "Authorization", "password"}.intersection(payload)
        if forbidden or payload.get("stream") is not False:
            logging.error("fake upstream rejected unsafe replay dispatch=%d", count)
            self.send_json(400, {"error": "replay normalization contract violated"})
            return
        request_id = self.headers.get("X-Request-ID", "")
        if not request_id.startswith("replay-"):
            self.send_json(400, {"error": "replay correlation id required"})
            return
        logging.info("fake upstream completed replay dispatch=%d request_id=%s", count, request_id)
        self.send_json(200, {
            "id": "fixture-chat-completion",
            "object": "chat.completion",
            "created": 0,
            "model": "fixture-model",
            "choices": [{
                "index": 0,
                "message": {"role": "assistant", "content": "fixture replay complete"},
                "finish_reason": "stop",
            }],
            "usage": {"prompt_tokens": 4, "completion_tokens": 4, "total_tokens": 8},
        }, request_id=request_id)


def serve(port):
    server = ThreadingHTTPServer(("127.0.0.1", port), FixtureHandler)
    server.state = FixtureState()
    logging.info("fake upstream listening on loopback port %d", port)
    try:
        server.serve_forever()
    finally:
        server.server_close()


def seed(psql, dsn):
    sql = r"""
INSERT INTO fg_request_logs (
    id, ts, request_id, endpoint, request_type, is_stream, model, backend,
    backend_type, status_code, is_success, input_tokens, output_tokens,
    total_tokens, cost, duration_ms, ttft_ms, tpot_ms, tokens_per_sec
) VALUES
    ('00000000-0000-0000-0000-00000000e901', now() - interval '12 minutes',
     'e2e-replay-original', '/v1/chat/completions', 'chat', false, 'fixture-model',
     'fusion-mlx', 'local', 200, true, 12, 8, 20, 0.010000, 240, 45, 20, 33.3),
    ('00000000-0000-0000-0000-00000000e902', now() - interval '10 minutes',
     'e2e-stream-true', '/v1/chat/completions', 'chat', true, 'fixture-model',
     'fusion-mlx', 'local', 200, true, 16, 12, 28, 0.020000, 420, 80, 24, 28.6),
    ('00000000-0000-0000-0000-00000000e903', now() - interval '8 minutes',
     'e2e-stream-false', '/v1/chat/completions', 'chat', false, 'fixture-model',
     'fusion-mlx', 'local', 200, true, 8, 4, 12, 0.005000, 180, 40, NULL, 22.2);

INSERT INTO fg_request_payloads (id, ts, req_body, resp_body)
SELECT id, ts, jsonb_build_object(
    'model', 'fixture-model',
    'messages', jsonb_build_array(jsonb_build_object('role', 'user', 'content', 'fixture replay')),
    'stream', true,
    'api_key', 'captured-secret',
    'authorization', 'Bearer captured-secret',
    'password', 'captured-secret'
), jsonb_build_object('id', 'original-response', 'choices', jsonb_build_array())
FROM fg_request_logs WHERE request_id = 'e2e-replay-original';

INSERT INTO fg_hw_samples (
    ts, sys_mem_ratio, mlx_mem_ratio, swap_page_rate, gpu_util, loaded_models, collection_error
) VALUES
    (now() - interval '6 minutes', 0.45, 0.25, 0, 0.40, 1, false),
    (now() - interval '4 minutes', 0.50, 0.30, 0, 0.55, 1, false),
    (now() - interval '2 minutes', 0.55, 0.35, 0, 0.60, 1, false);

INSERT INTO fg_anomalies (ts, detected_at, kind, backend, model, severity, evidence, status)
VALUES (
    now() - interval '7 minutes', now() - interval '6 minutes', 'latency_spike',
    'fusion-mlx', 'fixture-model', 'warning',
    '{"fixture":"fusion-gateway-investigation-e2e"}'::jsonb, 'open'
);
"""
    logging.info("seeding deterministic investigation fixtures")
    subprocess.run(
        [psql, "--no-psqlrc", "--set=ON_ERROR_STOP=1", "--quiet", dsn],
        input=sql,
        text=True,
        check=True,
    )


def main():
    parser = argparse.ArgumentParser()
    subparsers = parser.add_subparsers(dest="command", required=True)
    serve_parser = subparsers.add_parser("serve")
    serve_parser.add_argument("--port", type=int, required=True)
    seed_parser = subparsers.add_parser("seed")
    seed_parser.add_argument("--psql", required=True)
    seed_parser.add_argument("--dsn", required=True)
    args = parser.parse_args()
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
    if args.command == "serve":
        serve(args.port)
    else:
        seed(args.psql, args.dsn)


if __name__ == "__main__":
    main()
