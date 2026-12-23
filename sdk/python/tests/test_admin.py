"""管理口客户端的测试：对着一份最小的假管理口，检查它发出什么、登录几次、续期几次。"""

import datetime
import json
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from arkos_sdk import ArkosAdminClient, ArkosError

USER = "admin"
PASSWORD = "correct horse"
GRANTS = [{"bucket": "sdk-bucket", "prefix": "", "perm": "readwrite"}]


class FakeAdmin:
    """会登录、会续期，带对了令牌的请求才回答成功。"""

    def __init__(self):
        self.lock = threading.Lock()
        self.next = 0
        self.token = ""
        self.refresh = ""
        self.key_bodies = []
        self.key_hits = 0
        self.logins = 0
        self.login_attempts = 0
        self.renews = 0
        self.renew_attempts = 0
        self.password = PASSWORD
        self.buckets = []  # 已经存在的存储桶
        self.bucket_bodies = []  # 建存储桶接口收到的每一个请求体，被拒绝的也算
        self.lookup_status = 0  # 非 0 时查存储桶接口一律回这个状态码
        self.create_status = 0  # 非 0 时建存储桶接口一律回这个状态码
        self.race_on_create = False  # 查存储桶一律说不存在、建存储桶一律说已存在，模拟两个进程同时在建

    def handle(self, method, path, body, authorization):
        """返回 (HTTP 状态码, 说明, data)。"""
        with self.lock:
            if method == "POST" and path == "/api/v1/auth/login":
                self.login_attempts += 1
                if body.get("username") != USER or body.get("password") != self.password:
                    return 401, "用户名或密码不对", None
                self.logins += 1
                return 200, "操作成功", self._issue()
            if method == "POST" and path == "/api/v1/auth/refresh":
                self.renew_attempts += 1
                if not self.refresh or body.get("refreshToken") != self.refresh:
                    return 401, "登录已失效，请重新登录", None
                self.renews += 1
                return 200, "操作成功", self._issue()
            if path == "/api/v1/keys":
                self.key_hits += 1
            if authorization != f"Bearer {self.token}":
                return 401, "登录已失效，请重新登录", None
            if method == "POST" and path == "/api/v1/keys":
                self.key_bodies.append(json.dumps(body, ensure_ascii=False))
                return 200, "操作成功", {"accessKey": "AKTEST00000000000002", "secretKey": "SKTEST00000000000002", "name": "app", "enabled": True}
            if method == "GET" and path.startswith("/api/v1/buckets/"):
                if self.lookup_status:
                    return self.lookup_status, "没有权限", None
                name = path[len("/api/v1/buckets/"):]
                if name not in self.buckets or self.race_on_create:
                    return 404, "存储桶不存在", None
                return 200, "操作成功", None
            if method == "POST" and path == "/api/v1/buckets":
                self.bucket_bodies.append(json.dumps(body, ensure_ascii=False))
                if self.create_status:
                    return self.create_status, "服务端出了点问题", None
                if body.get("name") in self.buckets or self.race_on_create:
                    return 409, "桶已存在", None
                self.buckets.append(body.get("name"))
                return 200, "操作成功", None
            return 200, "操作成功", None

    def _issue(self):
        self.next += 1
        self.token, self.refresh = f"t{self.next}", f"r{self.next}"
        return {"accessToken": self.token, "refreshToken": self.refresh}

    def expire(self):
        """作废访问令牌，相当于登录状态过期了。"""
        with self.lock:
            self.token = "expired"

    def drop_session(self):
        """作废整个登录状态，续期也续不回来。"""
        with self.lock:
            self.token, self.refresh = "expired", ""

    def set_password(self, value):
        with self.lock:
            self.password = value

    def counts(self):
        with self.lock:
            return {
                "logins": self.logins,
                "login_attempts": self.login_attempts,
                "renews": self.renews,
                "renew_attempts": self.renew_attempts,
                "key_hits": self.key_hits,
            }


class Handler(BaseHTTPRequestHandler):
    def _handle(self):
        length = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(length) if length else b""
        try:
            body = json.loads(raw.decode("utf-8")) if raw else {}
        except ValueError:
            body = {}
        fake = self.server.fake
        status, msg, data = fake.handle(self.command, self.path, body, self.headers.get("Authorization"))
        payload = json.dumps({"code": status, "msg": msg, "data": data}).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    do_GET = do_POST = do_DELETE = _handle

    def log_message(self, *args):
        pass


class AdminClientTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.fake = FakeAdmin()
        cls.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        cls.server.fake = cls.fake
        cls.thread = threading.Thread(target=cls.server.serve_forever, daemon=True)
        cls.thread.start()

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()

    def setUp(self):
        self.fake = FakeAdmin()
        self.server.fake = self.fake
        self.client = self.new_client()

    def new_client(self, password=PASSWORD):
        return ArkosAdminClient(f"http://127.0.0.1:{self.server.server_address[1]}", USER, password)

    def assert_counts(self, **want):
        got = self.fake.counts()
        for name, value in want.items():
            self.assertEqual(got[name], value, f"{name}: got {got}, want {want}")

    def test_create_key_sends_expires_at(self):
        before = datetime.datetime.now(datetime.timezone.utc)
        key = self.client.create_key("app", GRANTS, expires_days=7)
        after = datetime.datetime.now(datetime.timezone.utc)
        self.assertEqual(key.access_key, "AKTEST00000000000002")
        self.assertTrue(key.secret_key)

        body = json.loads(self.fake.key_bodies[0])
        self.assertNotIn("expiresDays", body)
        expires_at = datetime.datetime.strptime(body["expiresAt"], "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=datetime.timezone.utc)
        seven_days = datetime.timedelta(days=7)
        self.assertLessEqual(before + seven_days - datetime.timedelta(seconds=1), expires_at)
        self.assertLessEqual(expires_at, after + seven_days)

    def test_create_key_without_expiry_sends_nothing(self):
        self.client.create_key("app", GRANTS)
        body = json.loads(self.fake.key_bodies[0])
        self.assertNotIn("expiresAt", body)
        self.assertNotIn("expiresDays", body)
        self.assertEqual(body["grants"], GRANTS)

    def test_renews_expired_token_without_new_login(self):
        self.client.create_key("app", GRANTS)
        self.fake.expire()
        self.client.create_key("app", GRANTS)
        self.assert_counts(logins=1, renews=1, key_hits=3)

    def test_relogins_when_session_is_gone(self):
        self.client.create_key("app", GRANTS)
        self.fake.drop_session()
        self.client.create_key("app", GRANTS)
        self.assert_counts(logins=2, login_attempts=2, renews=0, renew_attempts=1, key_hits=3)

    def test_gives_up_when_relogin_fails(self):
        self.client.create_key("app", GRANTS)
        self.fake.drop_session()
        self.fake.set_password("changed")
        with self.assertRaises(ArkosError) as caught:
            self.client.create_key("app", GRANTS)
        self.assertEqual(caught.exception.status, 401)
        self.assertIn("用户名或密码不对", str(caught.exception))
        # 续期试了一次、重新登录试了一次就报错，不会无限重试
        self.assert_counts(logins=1, login_attempts=2, renew_attempts=1, key_hits=2)

    def test_wrong_password_is_not_retried(self):
        client = self.new_client(password="something else")
        with self.assertRaises(ArkosError) as caught:
            client.create_key("app", GRANTS)
        self.assertEqual(caught.exception.status, 401)
        self.assertIn("用户名或密码不对", str(caught.exception))
        self.assert_counts(login_attempts=1, key_hits=0)

    def test_renew_is_shared_across_threads(self):
        self.client.create_key("app", GRANTS)
        self.fake.expire()
        workers = 16
        start = threading.Barrier(workers)
        errors = []

        def work():
            try:
                start.wait()
                self.client.create_key("app", GRANTS)
            except Exception as e:  # noqa: BLE001 - 记下来，在主线程里断言
                errors.append(e)

        threads = [threading.Thread(target=work) for _ in range(workers)]
        for t in threads:
            t.start()
        for t in threads:
            t.join()
        self.assertEqual(errors, [])
        # 16 个线程只触发一次续期、不产生新的登录
        counts = self.fake.counts()
        self.assert_counts(logins=1, login_attempts=1, renews=1, renew_attempts=1)
        self.assertGreaterEqual(counts["key_hits"], 18)
        self.assertLessEqual(counts["key_hits"], 33)

    def test_bucket_exists(self):
        self.fake.buckets.append("photos")
        self.assertTrue(self.client.bucket_exists("photos"))
        self.assertFalse(self.client.bucket_exists("videos"))
        self.assert_counts(logins=1)

    def test_ensure_bucket_creates_then_does_nothing(self):
        self.assertTrue(self.client.ensure_bucket("photos"))
        self.assertFalse(self.client.ensure_bucket("photos"))
        self.assertEqual(self.fake.bucket_bodies, ['{"name": "photos", "publicRead": false, "quotaBytes": 0}'])
        self.assertEqual(self.fake.buckets, ["photos"])

    def test_ensure_bucket_public_read_and_quota(self):
        self.assertTrue(self.client.ensure_bucket("static-site", public_read=True, quota_bytes=1024))
        body = json.loads(self.fake.bucket_bodies[0])
        self.assertEqual(body, {"name": "static-site", "publicRead": True, "quotaBytes": 1024})

    def test_ensure_bucket_keeps_existing_bucket(self):
        self.fake.buckets.append("photos")
        self.assertFalse(self.client.ensure_bucket("photos", public_read=True))
        self.assertEqual(self.fake.bucket_bodies, [])

    def test_ensure_bucket_when_another_process_created_it_first(self):
        self.fake.race_on_create = True
        self.assertFalse(self.client.ensure_bucket("photos"))
        self.assertEqual(len(self.fake.bucket_bodies), 1)

    def test_ensure_bucket_stops_when_lookup_fails(self):
        self.fake.lookup_status = 403
        with self.assertRaises(ArkosError) as caught:
            self.client.ensure_bucket("photos")
        self.assertEqual(caught.exception.status, 403)
        self.assertEqual(self.fake.bucket_bodies, [])

    def test_ensure_bucket_reports_create_failure(self):
        self.fake.create_status = 500
        with self.assertRaises(ArkosError) as caught:
            self.client.ensure_bucket("photos")
        self.assertEqual(caught.exception.status, 500)

    def test_create_bucket_with_key_fails_on_existing_bucket(self):
        self.fake.buckets.append("photos")
        with self.assertRaises(ArkosError) as caught:
            self.client.create_bucket_with_key("photos")
        self.assertEqual(caught.exception.status, 409)
        self.assert_counts(logins=1, key_hits=0)


if __name__ == "__main__":
    unittest.main()
