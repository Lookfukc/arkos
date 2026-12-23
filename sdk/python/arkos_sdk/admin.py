"""arkos 管理口 Python 客户端：用于通过代码建桶与创建访问密钥。"""

from __future__ import annotations

import datetime
import json
import threading
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass
from typing import Any, Dict, List, Optional

from .client import ArkosError


@dataclass
class CreatedKey:
    access_key: str
    secret_key: str
    name: str
    enabled: bool = True


class ArkosAdminClient:
    """用管理员账号调用管理口。

    第一次调用时登录。登录状态过期后，下一次调用会自动续期（续不了就重新登录）并重试一次，
    调用方不用自己处理 401。账号密码不对、账号被停用等情况下抛出 ArkosError（status 为 401 或 403）。
    同一个实例可以在线程之间共用。
    """

    def __init__(self, endpoint: str, username: str, password: str, *, timeout: Optional[float] = None) -> None:
        raw = endpoint if "://" in endpoint else f"http://{endpoint}"
        self._endpoint = raw.rstrip("/")
        self._username = username
        self._password = password
        self._timeout = timeout
        self._token = ""
        self._refresh_token = ""
        # 保护上面两个令牌，并保证同一时刻只有一个线程在登录或续期
        self._lock = threading.Lock()

    def login(self) -> None:
        """用账号密码登录，替换掉当前的登录状态。"""
        with self._lock:
            self._login()

    def create_bucket(self, name: str, *, public_read: bool = False, quota_bytes: int = 0) -> None:
        self._call("POST", "/api/v1/buckets", {"name": name, "publicRead": public_read, "quotaBytes": quota_bytes})

    def create_key(self, name: str, grants: List[Dict[str, str]], *, expires_days: int = 0) -> CreatedKey:
        """创建访问密钥，返回的 secret_key 只在这一次给出。expires_days 是有效天数，0 表示永不过期。"""
        payload: Dict[str, Any] = {"name": name, "grants": grants}
        if expires_days > 0:
            # 有效期换算成绝对的过期时间（ISO 8601，UTC）传给服务端
            expires_at = datetime.datetime.now(datetime.timezone.utc).replace(microsecond=0)
            payload["expiresAt"] = _iso_utc(expires_at + datetime.timedelta(days=expires_days))
        d = self._call("POST", "/api/v1/keys", payload)
        return CreatedKey(
            access_key=d["accessKey"],
            secret_key=d["secretKey"],
            name=d.get("name", name),
            enabled=bool(d.get("enabled", True)),
        )

    def delete_key(self, access_key: str) -> None:
        self._call("DELETE", f"/api/v1/keys/{urllib.parse.quote(access_key, safe='')}")

    def create_bucket_with_key(
        self,
        bucket: str,
        *,
        key_name: str = "",
        perm: str = "readwrite",
        public_read: bool = False,
        quota_bytes: int = 0,
        expires_days: int = 0,
    ) -> CreatedKey:
        """一步完成：创建存储桶 + 为该桶创建专属授权密钥。"""
        self.create_bucket(bucket, public_read=public_read, quota_bytes=quota_bytes)
        return self.create_key(
            key_name or f"{bucket}-key",
            [{"bucket": bucket, "prefix": "", "perm": perm}],
            expires_days=expires_days,
        )

    # ---- 内部 ----

    def _call(self, method: str, path: str, body: Optional[Dict[str, Any]] = None, *, auth: bool = True) -> Any:
        token = ""
        if auth:
            with self._lock:
                if not self._token:
                    self._login()
                token = self._token
        try:
            return self._request(method, path, body, token)
        except ArkosError as e:
            if e.status != 401:
                raise
        # 登录状态失效：换一对令牌再试一次；还不行就把那次的错误抛出去
        return self._request(method, path, body, self._renew(token))

    def _renew(self, stale: str) -> str:
        with self._lock:
            if self._token and self._token != stale:
                return self._token  # 别的线程已经换好了
            try:
                self._refresh()
            except ArkosError:
                self._login()  # 续不了（会话已作废，或超过七天没用过）就重新登录
            return self._token

    def _login(self) -> None:
        data = self._request("POST", "/api/v1/auth/login", {"username": self._username, "password": self._password})
        self._token = data["accessToken"]
        self._refresh_token = data.get("refreshToken", "")

    def _refresh(self) -> None:
        data = self._request("POST", "/api/v1/auth/refresh", {"refreshToken": self._refresh_token})
        self._token = data["accessToken"]
        self._refresh_token = data.get("refreshToken", "")

    def _request(self, method: str, path: str, body: Optional[Dict[str, Any]] = None, token: str = "") -> Any:
        headers: Dict[str, str] = {}
        data = None
        if body is not None:
            data = json.dumps(body).encode("utf-8")
            headers["Content-Type"] = "application/json"
        if token:
            headers["Authorization"] = f"Bearer {token}"
        req = urllib.request.Request(f"{self._endpoint}{path}", data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=self._timeout) as resp:
                status, text = resp.status, resp.read().decode("utf-8")
        except urllib.error.HTTPError as e:
            status, text = e.code, e.read().decode("utf-8", errors="replace")
        return _unwrap(status, text)


def _unwrap(status: int, text: str) -> Any:
    """拆管理口的响应：HTTP 200 且业务码 200 时返回 data，否则抛出 ArkosError（说明取服务端给的 msg）。"""
    if status == 204:
        return None
    env = _parse(text)
    code = env.get("code")
    if not isinstance(code, int):
        code = status
    if status != 200 or code != 200:
        message = str(env.get("msg") or text.strip() or "admin call failed")
        raise ArkosError(code, message)
    return env.get("data")


def _parse(text: str) -> Dict[str, Any]:
    """把管理口的响应体解析成字典；不是 JSON 对象时返回空字典。"""
    try:
        env = json.loads(text)
    except ValueError:
        return {}
    return env if isinstance(env, dict) else {}


def _iso_utc(t: datetime.datetime) -> str:
    return t.astimezone(datetime.timezone.utc).isoformat().replace("+00:00", "Z")
