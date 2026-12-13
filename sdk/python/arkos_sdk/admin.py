"""arkos 管理口 Python 客户端：用于通过代码建桶与创建访问密钥。"""

from __future__ import annotations

import json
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
    def __init__(self, endpoint: str, username: str, password: str, *, timeout: Optional[float] = None) -> None:
        raw = endpoint if "://" in endpoint else f"http://{endpoint}"
        self._endpoint = raw.rstrip("/")
        self._username = username
        self._password = password
        self._timeout = timeout
        self._token = ""

    def login(self) -> None:
        data = self._call("POST", "/api/v1/auth/login", {"username": self._username, "password": self._password}, auth=False)
        self._token = data["accessToken"]

    def create_bucket(self, name: str, *, public_read: bool = False, quota_bytes: int = 0) -> None:
        self._call("POST", "/api/v1/buckets", {"name": name, "publicRead": public_read, "quotaBytes": quota_bytes})

    def create_key(self, name: str, grants: List[Dict[str, str]], *, expires_days: int = 0) -> CreatedKey:
        payload: Dict[str, Any] = {"name": name, "grants": grants}
        if expires_days > 0:
            payload["expiresDays"] = expires_days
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

    def _call(self, method: str, path: str, body: Optional[Dict[str, Any]] = None, *, auth: bool = True) -> Any:
        if auth and not self._token:
            self.login()
        headers: Dict[str, str] = {}
        data = None
        if body is not None:
            data = json.dumps(body).encode("utf-8")
            headers["Content-Type"] = "application/json"
        if auth:
            headers["Authorization"] = f"Bearer {self._token}"
        req = urllib.request.Request(f"{self._endpoint}{path}", data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=self._timeout) as resp:
                env = json.loads(resp.read().decode("utf-8"))
        except urllib.error.HTTPError as e:
            msg = e.read().decode("utf-8", errors="replace").strip()
            raise ArkosError(e.code, msg) from None
        if env.get("code") != 200:
            raise ArkosError(_status_of(env.get("code")), str(env.get("msg") or "admin call failed"))
        return env.get("data")


def _status_of(code: Any) -> int:
    """管理口的业务码就是 HTTP 状态码；拿不到整数时按 500 处理。"""
    try:
        return int(code)
    except (TypeError, ValueError):
        return 500
