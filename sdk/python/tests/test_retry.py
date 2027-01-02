"""超时和重试的测试：对着一个按脚本应答的假服务端，检查「暂时不可用」时重试、连接断了只在读取时重试、
等待应答有时限。"""

import threading
import time
import unittest
import urllib.error
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from arkos_sdk import ArkosAdminClient, ArkosClient, ArkosError

ACCESS_KEY = "AKTEST00000000000001"
SECRET_KEY = "SKTEST00000000000001"
LOGIN_OK = (200, b'{"code":200,"data":{"accessToken":"t1","refreshToken":"r1","expiresIn":3600}}')
ADMIN_OK = (200, b'{"code":200,"data":{}}')


class Script:
    """每个路径一份应答脚本，按请求先后依次执行，用完最后一条就一直用它。

    一步是 (状态码, 应答体) 或者 (状态码, 应答体, 附加的响应头)；状态码 0 表示不回应答、直接把连接断开。
    wait 是每次应答之前先等的时间（秒），用来模拟服务端迟迟不应答。
    """

    def __init__(self):
        self.lock = threading.Lock()
        self.calls = {}
        self.plan = {}
        self.bodies = {}  # 每个路径收到的请求体，按先后排
        self.wait = 0.0

    def on(self, path, *steps):
        self.plan[path] = list(steps)

    def take(self, path):
        with self.lock:
            n = self.calls.get(path, 0)
            self.calls[path] = n + 1
            steps = self.plan.get(path, [(404, b"")])
            return steps[min(n, len(steps) - 1)]

    def count(self, path):
        return self.calls.get(path, 0)


class Handler(BaseHTTPRequestHandler):
    def _handle(self):
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length) if length else b""
        script = self.server.script
        path = self.path.split("?", 1)[0]
        with script.lock:
            script.bodies.setdefault(path, []).append(body)
        step = script.take(path)
        status, payload, extra = step[0], step[1], (step[2] if len(step) > 2 else {})
        if script.wait:
            time.sleep(script.wait)
        if status == 0:
            self.close_connection = True
            self.connection.close()
            return
        self.send_response(status)
        for name, value in extra.items():
            self.send_header(name, value)
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        if payload and self.command != "HEAD":
            self.wfile.write(payload)

    do_HEAD = do_PUT = do_GET = do_DELETE = do_POST = _handle

    def log_message(self, *args):
        pass


class RetryTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        # 故意断开连接的那几步会在服务端这边留下一条「连接被中止」，不算错误
        cls.server.handle_error = lambda *args: None
        cls.thread = threading.Thread(target=cls.server.serve_forever, daemon=True)
        cls.thread.start()

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()

    def setUp(self):
        self.script = Script()
        self.server.script = self.script
        origin = f"http://127.0.0.1:{self.server.server_address[1]}"
        self.client = ArkosClient(origin, ACCESS_KEY, SECRET_KEY, timeout=5, retry_delay=0.01)
        self.admin = ArkosAdminClient(origin, "admin", "pw", timeout=5, retry_delay=0.01)

    def test_get_is_retried_while_the_server_is_unavailable(self):
        self.script.on("/books/a.txt", (503, b"try later"), (503, b"try later"), (200, b"hello"))
        data, _ = self.client.get("books", "a.txt")
        self.assertEqual((data, self.script.count("/books/a.txt")), (b"hello", 3))

    def test_put_is_retried_and_the_body_is_sent_again_in_full(self):
        self.script.on("/books/b.txt", (503, b""), (200, b""))
        big = b"0123456789abcdef" * 65536  # 1 MiB
        self.client.put("books", "b.txt", big)
        self.assertEqual(self.script.bodies["/books/b.txt"], [big, big])

    def test_list_is_retried(self):
        xml = b'<?xml version="1.0"?><ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>'
        self.script.on("/books", (503, b""), (200, xml))
        self.assertEqual(self.client.list("books"), [])
        self.assertEqual(self.script.count("/books"), 2)

    def test_a_broken_connection_is_retried_only_for_reads(self):
        self.script.on("/books/a.txt", (0, b""), (200, b"hello"))
        data, _ = self.client.get("books", "a.txt")
        self.assertEqual((data, self.script.count("/books/a.txt")), (b"hello", 2))

        self.script.on("/books/b.txt", (0, b""), (200, b""))
        with self.assertRaises(Exception):
            self.client.put("books", "b.txt", b"x")
        self.assertEqual(self.script.count("/books/b.txt"), 1)

    def test_retries_stop_and_the_last_answer_is_raised(self):
        self.script.on("/books/a.txt", (503, b"still down"))
        with self.assertRaises(ArkosError) as caught:
            self.client.get("books", "a.txt")
        self.assertEqual((caught.exception.status, self.script.count("/books/a.txt")), (503, 4))

    def test_retry_after_is_honoured(self):
        self.script.on("/books/a.txt", (503, b"", {"Retry-After": "1"}), (200, b"hello"))
        start = time.monotonic()
        self.client.get("books", "a.txt")
        self.assertGreaterEqual(time.monotonic() - start, 0.9)

    def test_no_retries_when_asked(self):
        self.script.on("/books/a.txt", (503, b""), (200, b"hello"))
        client = ArkosClient(self.client._origin, ACCESS_KEY, SECRET_KEY, timeout=5, max_retries=-1)
        with self.assertRaises(ArkosError):
            client.get("books", "a.txt")
        self.assertEqual(self.script.count("/books/a.txt"), 1)

    def test_waiting_for_the_answer_has_a_limit(self):
        self.script.on("/books/slow.txt", (200, b"late"))
        self.script.wait = 0.6
        slow = ArkosClient(self.client._origin, ACCESS_KEY, SECRET_KEY, timeout=0.1)
        start = time.monotonic()
        with self.assertRaises((urllib.error.URLError, TimeoutError)):
            slow.get("books", "slow.txt")
        self.assertLess(time.monotonic() - start, 0.5)

    def test_admin_calls_are_retried_and_have_a_limit(self):
        self.script.on("/api/v1/auth/login", (503, b""), (503, b""), LOGIN_OK)
        self.script.on("/api/v1/keys/K1", ADMIN_OK)
        self.admin.delete_key("K1")
        self.assertEqual(self.script.count("/api/v1/auth/login"), 3)

        self.script.on("/api/v1/auth/login", LOGIN_OK)
        self.script.on("/api/v1/keys/K2", (200, b"", {}))
        self.script.wait = 0.6
        admin = ArkosAdminClient(self.admin._endpoint, "admin", "pw", timeout=0.1)
        start = time.monotonic()
        with self.assertRaises((urllib.error.URLError, TimeoutError)):
            admin.delete_key("K2")
        self.assertLess(time.monotonic() - start, 0.5)


if __name__ == "__main__":
    unittest.main()
