"""数据口客户端的测试：对着一份只认「查存储桶」「建存储桶」的假数据口，检查存储桶相关的请求。"""

import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from arkos_sdk import ArkosClient, ArkosError

ACCESS_KEY = "AKTEST00000000000001"
SECRET_KEY = "SKTEST00000000000001"


class FakeDataPort:
    """存在的存储桶记在 buckets 里。put_status 非 0 时建存储桶一律回这个状态码。"""

    def __init__(self, *buckets):
        self.lock = threading.Lock()
        self.buckets = set(buckets)
        self.puts = []  # 每一个建存储桶请求的 (路径, Authorization)
        self.head_hits = 0
        self.put_status = 0

    def handle(self, method, path, authorization):
        """返回 (HTTP 状态码, 应答体)。"""
        with self.lock:
            if method == "HEAD":
                self.head_hits += 1
                return (200, b"") if path[1:] in self.buckets else (404, b"")
            if method == "PUT":
                self.puts.append((path, authorization))
                if self.put_status:
                    return self.put_status, b""
                if path[1:] in self.buckets:
                    return 409, b"BucketAlreadyOwnedByYou"
                self.buckets.add(path[1:])
                return 200, b""
            return 204, b""


class Handler(BaseHTTPRequestHandler):
    def _handle(self):
        length = int(self.headers.get("Content-Length") or 0)
        if length:
            self.rfile.read(length)
        status, payload = self.server.fake.handle(self.command, self.path, self.headers.get("Authorization"))
        self.send_response(status)
        if self.command != "HEAD":
            self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        if payload and self.command != "HEAD":
            self.wfile.write(payload)

    do_HEAD = do_PUT = do_GET = do_DELETE = _handle

    def log_message(self, *args):
        pass


class BucketTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        cls.thread = threading.Thread(target=cls.server.serve_forever, daemon=True)
        cls.thread.start()

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()

    def setUp(self):
        self.fake = FakeDataPort()
        self.server.fake = self.fake
        self.client = self.new_client()

    def new_client(self):
        return ArkosClient(f"http://127.0.0.1:{self.server.server_address[1]}", ACCESS_KEY, SECRET_KEY)

    def test_bucket_exists(self):
        self.fake.buckets.add("photos")
        self.assertTrue(self.client.bucket_exists("photos"))
        self.assertFalse(self.client.bucket_exists("videos"))
        self.assertEqual(self.fake.head_hits, 2)

    def test_ensure_bucket_creates_once(self):
        self.assertTrue(self.client.ensure_bucket("photos"))
        self.assertFalse(self.client.ensure_bucket("photos"))
        self.assertEqual([path for path, _ in self.fake.puts], ["/photos"])

    def test_ensure_bucket_requests_are_signed(self):
        self.client.ensure_bucket("photos")
        path, auth = self.fake.puts[0]
        self.assertEqual(path, "/photos")
        self.assertTrue(auth.startswith(f"AWS4-HMAC-SHA256 Credential={ACCESS_KEY}/"), auth)

    def test_ensure_bucket_when_another_process_created_it_first(self):
        self.fake.put_status = 409
        self.assertFalse(self.client.ensure_bucket("photos"))
        self.assertEqual(len(self.fake.puts), 1)

    def test_ensure_bucket_reports_failure(self):
        self.fake.put_status = 403
        with self.assertRaises(ArkosError) as caught:
            self.client.ensure_bucket("photos")
        self.assertEqual(caught.exception.status, 403)


if __name__ == "__main__":
    unittest.main()
