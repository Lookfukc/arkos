"""arkos 对象存储官方 Python SDK（仅依赖 Python 标准库，零第三方依赖）。"""

from __future__ import annotations

import datetime as _dt
import email.utils
import hashlib
import hmac
import http.client
import os
import socket
import time
import urllib.error
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ET
from dataclasses import dataclass
from typing import Callable, Dict, List, Mapping, Optional, Tuple

DEFAULT_REGION = "us-east-1"
DEFAULT_PART_SIZE = 8 * 1024 * 1024  # 8 MB
DEFAULT_MULTIPART_THRESHOLD = 16 * 1024 * 1024  # 16 MB
# 连接和每次收发数据的最长等待时间（秒）
DEFAULT_TIMEOUT = 60.0
# 服务端回「暂时不可用」、或者读取时连接出了问题，最多重试这么多次
DEFAULT_MAX_RETRIES = 3
# 第一次重试之前等的时间（秒），之后逐次加倍
DEFAULT_RETRY_DELAY = 0.2
# 服务端在 Retry-After 里要求等的时间超过这个数（秒）时不照办，按自己的节奏重试
MAX_RETRY_AFTER = 3.0


class ArkosError(RuntimeError):
    def __init__(self, status: int, message: str) -> None:
        super().__init__(f"arkos: HTTP {status}: {message}")
        self.status = status
        self.message = message


@dataclass
class ObjectInfo:
    key: str
    size: int = 0
    etag: str = ""
    content_type: str = ""
    # 最后修改时间，ISO-8601（UTC）。列举来自 S3 XML，head / get 由响应头的 HTTP 日期转换而来。
    last_modified: str = ""


@dataclass
class CompletedPart:
    part_number: int
    etag: str


class ArkosClient:
    def __init__(
        self,
        endpoint: str,
        access_key: str,
        secret_key: str,
        *,
        region: str = DEFAULT_REGION,
        part_size: int = DEFAULT_PART_SIZE,
        multipart_threshold: int = DEFAULT_MULTIPART_THRESHOLD,
        timeout: Optional[float] = None,
        max_retries: Optional[int] = None,
        retry_delay: float = DEFAULT_RETRY_DELAY,
    ) -> None:
        raw = endpoint if "://" in endpoint else f"http://{endpoint}"
        self._endpoint = urllib.parse.urlparse(raw.rstrip("/"))
        self._origin = f"{self._endpoint.scheme}://{self._endpoint.netloc}"
        self._host = self._endpoint.netloc
        self._access_key = access_key
        self._secret_key = secret_key
        self._region = region or DEFAULT_REGION
        self._part_size = part_size if part_size > 0 else DEFAULT_PART_SIZE
        self._threshold = multipart_threshold if multipart_threshold > 0 else DEFAULT_MULTIPART_THRESHOLD
        self._timeout = DEFAULT_TIMEOUT if timeout is None else timeout
        if self._timeout <= 0:
            raise ValueError("timeout must be greater than 0")
        self._max_retries = DEFAULT_MAX_RETRIES if max_retries is None else max_retries
        self._retry_delay = max(retry_delay, 0.0)

    def create_bucket(self, bucket: str) -> None:
        """创建私有存储桶。存储桶已经存在时抛出 status 为 409 的 ArkosError。"""
        self._request("PUT", f"/{_aws_encode(bucket)}")

    def bucket_exists(self, bucket: str) -> bool:
        """存储桶存在返回 True，不存在返回 False。

        其它失败（没有权限、网络错误等）抛出 ArkosError，这时不能当作存储桶不存在。
        """
        try:
            self._request("HEAD", f"/{_aws_encode(bucket)}")
        except ArkosError as e:
            if e.status == 404:
                return False
            raise
        return True

    def ensure_bucket(self, bucket: str) -> bool:
        """存储桶不存在时创建它并返回 True；已经存在时什么都不做并返回 False。

        通过数据口完成：密钥需要有管理存储桶的权限，建出来的是私有存储桶。
        需要公开读或容量配额时，改用 ArkosAdminClient.ensure_bucket。
        """
        if self.bucket_exists(bucket):
            return False
        try:
            self.create_bucket(bucket)
        except ArkosError as e:
            if e.status == 409:  # 另一个进程刚好建好了
                return False
            raise
        return True

    def delete_bucket(self, bucket: str) -> None:
        self._request("DELETE", f"/{_aws_encode(bucket)}")

    def put(
        self,
        bucket: str,
        key: str,
        data: bytes | str,
        *,
        content_type: str = "application/octet-stream",
        part_size: Optional[int] = None,
        on_progress: Optional[Callable[[int, int], None]] = None,
    ) -> ObjectInfo:
        raw = data.encode("utf-8") if isinstance(data, str) else bytes(data)
        if len(raw) >= self._threshold:
            return self._put_bytes_multipart(bucket, key, raw, content_type, part_size or self._part_size, on_progress)
        _, headers = self._request("PUT", _object_path(bucket, key), headers={"Content-Type": content_type}, body=raw)
        if on_progress:
            on_progress(len(raw), len(raw))
        return ObjectInfo(
            key=key,
            size=len(raw),
            etag=(headers.get("ETag") or "").strip('"'),
            content_type=content_type,
        )

    def put_file(
        self,
        bucket: str,
        key: str,
        file_path: str,
        *,
        content_type: str = "application/octet-stream",
        part_size: Optional[int] = None,
        on_progress: Optional[Callable[[int, int], None]] = None,
    ) -> ObjectInfo:
        total = os.path.getsize(file_path)
        if total < self._threshold:
            with open(file_path, "rb") as f:
                return self.put(bucket, key, f.read(), content_type=content_type, on_progress=on_progress)
        ps = part_size or self._part_size
        upload_id = self.init_multipart(bucket, key, content_type=content_type)
        parts: List[CompletedPart] = []
        uploaded = 0
        try:
            with open(file_path, "rb") as f:
                part_num = 1
                while True:
                    chunk = f.read(ps)
                    if not chunk:
                        break
                    parts.append(self.upload_part(bucket, key, upload_id, part_num, chunk))
                    part_num += 1
                    uploaded += len(chunk)
                    if on_progress:
                        on_progress(uploaded, total)
            info = self.complete_multipart(bucket, key, upload_id, parts)
            info.size = total
            info.content_type = content_type
            return info
        except Exception:
            try:
                self.abort_multipart(bucket, key, upload_id)
            except Exception:
                pass
            raise

    def get(self, bucket: str, key: str) -> Tuple[bytes, ObjectInfo]:
        body, headers = self._request("GET", _object_path(bucket, key))
        info = ObjectInfo(
            key=key,
            size=len(body),
            etag=(headers.get("ETag") or "").strip('"'),
            content_type=headers.get("Content-Type") or "",
            last_modified=_iso_utc(headers.get("Last-Modified")),
        )
        return body, info

    def head(self, bucket: str, key: str) -> ObjectInfo:
        _, headers = self._request("HEAD", _object_path(bucket, key))
        return ObjectInfo(
            key=key,
            size=int(headers.get("Content-Length") or "0"),
            etag=(headers.get("ETag") or "").strip('"'),
            content_type=headers.get("Content-Type") or "",
            last_modified=_iso_utc(headers.get("Last-Modified")),
        )

    def delete(self, bucket: str, key: str) -> None:
        self._request("DELETE", _object_path(bucket, key))

    def list(self, bucket: str, prefix: str = "") -> List[ObjectInfo]:
        query = {"list-type": "2"}
        if prefix:
            query["prefix"] = prefix
        body, _ = self._request("GET", f"/{_aws_encode(bucket)}", query=query)
        root = ET.fromstring(body)
        ns = root.tag.split("}")[0] + "}" if "}" in root.tag else ""
        items: List[ObjectInfo] = []
        for elem in root.findall(f"{ns}Contents"):
            items.append(
                ObjectInfo(
                    key=(elem.findtext(f"{ns}Key") or ""),
                    size=int(elem.findtext(f"{ns}Size") or "0"),
                    etag=(elem.findtext(f"{ns}ETag") or "").strip('"'),
                    last_modified=(elem.findtext(f"{ns}LastModified") or ""),
                )
            )
        return items

    # ---- 分片上传底层接口 ----

    def init_multipart(self, bucket: str, key: str, content_type: str = "application/octet-stream") -> str:
        body, _ = self._request(
            "POST",
            _object_path(bucket, key),
            query={"uploads": ""},
            headers={"Content-Type": content_type},
        )
        root = ET.fromstring(body)
        ns = root.tag.split("}")[0] + "}" if "}" in root.tag else ""
        upload_id = root.findtext(f"{ns}UploadId") or ""
        if not upload_id:
            raise ArkosError(500, "empty UploadId")
        return upload_id

    def upload_part(self, bucket: str, key: str, upload_id: str, part_number: int, data: bytes) -> CompletedPart:
        _, headers = self._request(
            "PUT",
            _object_path(bucket, key),
            query={"partNumber": str(part_number), "uploadId": upload_id},
            body=data,
        )
        return CompletedPart(part_number=part_number, etag=(headers.get("ETag") or "").strip('"'))

    def complete_multipart(
        self, bucket: str, key: str, upload_id: str, parts: List[CompletedPart]
    ) -> ObjectInfo:
        xml_parts = "".join(
            f'<Part><PartNumber>{p.part_number}</PartNumber><ETag>"{p.etag.strip(chr(34))}"</ETag></Part>'
            for p in parts
        )
        payload = f"<CompleteMultipartUpload>{xml_parts}</CompleteMultipartUpload>".encode("utf-8")
        body, _ = self._request(
            "POST",
            _object_path(bucket, key),
            query={"uploadId": upload_id},
            headers={"Content-Type": "application/xml"},
            body=payload,
        )
        etag = ""
        try:
            root = ET.fromstring(body)
            ns = root.tag.split("}")[0] + "}" if "}" in root.tag else ""
            etag = (root.findtext(f"{ns}ETag") or "").strip('"')
        except Exception:
            pass
        info = ObjectInfo(key=key, etag=etag)
        # 合并接口的响应里没有大小和类型，补一次 head 拿准；head 失败不影响“已合并成功”这个事实。
        try:
            filled = self.head(bucket, key)
        except ArkosError:
            return info
        filled.etag = etag or filled.etag
        return filled

    def abort_multipart(self, bucket: str, key: str, upload_id: str) -> None:
        self._request("DELETE", _object_path(bucket, key), query={"uploadId": upload_id})

    # ---- 预签名临时链接 ----

    def presign_get(self, bucket: str, key: str, expires_seconds: int = 3600) -> str:
        return self._presign("GET", bucket, key, expires_seconds)

    def presign_put(self, bucket: str, key: str, expires_seconds: int = 3600) -> str:
        return self._presign("PUT", bucket, key, expires_seconds)

    def _put_bytes_multipart(
        self,
        bucket: str,
        key: str,
        raw: bytes,
        content_type: str,
        part_size: int,
        on_progress: Optional[Callable[[int, int], None]],
    ) -> ObjectInfo:
        upload_id = self.init_multipart(bucket, key, content_type=content_type)
        parts: List[CompletedPart] = []
        total = len(raw)
        offset = 0
        part_num = 1
        try:
            while offset < total:
                end = min(offset + part_size, total)
                parts.append(self.upload_part(bucket, key, upload_id, part_num, raw[offset:end]))
                part_num += 1
                offset = end
                if on_progress:
                    on_progress(offset, total)
            info = self.complete_multipart(bucket, key, upload_id, parts)
            info.size = total
            info.content_type = content_type
            return info
        except Exception:
            try:
                self.abort_multipart(bucket, key, upload_id)
            except Exception:
                pass
            raise

    def _presign(self, method: str, bucket: str, key: str, expires_seconds: int) -> str:
        secs = expires_seconds if expires_seconds > 0 else 3600
        now = _dt.datetime.now(_dt.timezone.utc)
        amz_date = now.strftime("%Y%m%dT%H%M%SZ")
        date_stamp = now.strftime("%Y%m%d")
        scope = f"{date_stamp}/{self._region}/s3/aws4_request"
        raw_path = _object_path(bucket, key)
        q = {
            "X-Amz-Algorithm": "AWS4-HMAC-SHA256",
            "X-Amz-Credential": f"{self._access_key}/{scope}",
            "X-Amz-Date": amz_date,
            "X-Amz-Expires": str(secs),
            "X-Amz-SignedHeaders": "host",
        }
        canon_query = _canonical_query(q)
        canon_req = "\n".join([method, raw_path, canon_query, f"host:{self._host}\n", "host", "UNSIGNED-PAYLOAD"])
        sts = "\n".join(["AWS4-HMAC-SHA256", amz_date, scope, _sha256_hex(canon_req.encode("utf-8"))])
        sig = hmac.new(_signing_key(self._secret_key, date_stamp, self._region), sts.encode("utf-8"), hashlib.sha256).hexdigest()
        return f"{self._origin}{raw_path}?{canon_query}&X-Amz-Signature={sig}"

    def _request(
        self,
        method: str,
        raw_path: str,
        *,
        query: Optional[Dict[str, str]] = None,
        headers: Optional[Dict[str, str]] = None,
        body: bytes = b"",
    ) -> Tuple[bytes, Mapping[str, str]]:
        attempt, delay = 0, self._retry_delay
        while True:
            try:
                return self._attempt(method, raw_path, query=query, headers=headers, body=body)
            except urllib.error.HTTPError as e:
                # 服务端回「暂时不可用」：等一等再试，Retry-After 说了等多久就按它说的等。
                if e.code != 503 or attempt >= self._max_retries:
                    msg = e.read().decode("utf-8", errors="replace").strip()
                    raise ArkosError(e.code, msg) from None
                wait = retry_after(e.headers.get("Retry-After"))
            except (urllib.error.URLError, OSError, http.client.HTTPException) as e:
                # 连不上、连接被断开：读取可以再试一次；带请求体的写入不知道服务端执行了没有，不重试。
                # 超时不重试：服务端只是慢，再发一次只会更慢。
                if _is_timeout(e) or method not in ("GET", "HEAD", "DELETE") or attempt >= self._max_retries:
                    raise
                wait = None
            attempt += 1
            time.sleep(max(wait or 0.0, delay))
            delay *= 2

    def _attempt(
        self,
        method: str,
        raw_path: str,
        *,
        query: Optional[Dict[str, str]] = None,
        headers: Optional[Dict[str, str]] = None,
        body: bytes = b"",
    ) -> Tuple[bytes, Mapping[str, str]]:
        payload_hash = _sha256_hex(body)
        now = _dt.datetime.now(_dt.timezone.utc)
        amz_date = now.strftime("%Y%m%dT%H%M%SZ")
        date_stamp = now.strftime("%Y%m%d")
        scope = f"{date_stamp}/{self._region}/s3/aws4_request"
        canon_query = _canonical_query(query or {})
        canon_headers = f"host:{self._host}\nx-amz-content-sha256:{payload_hash}\nx-amz-date:{amz_date}\n"
        signed_headers = "host;x-amz-content-sha256;x-amz-date"
        canon_req = "\n".join([method, raw_path, canon_query, canon_headers, signed_headers, payload_hash])
        sts = "\n".join(["AWS4-HMAC-SHA256", amz_date, scope, _sha256_hex(canon_req.encode("utf-8"))])
        sig = hmac.new(_signing_key(self._secret_key, date_stamp, self._region), sts.encode("utf-8"), hashlib.sha256).hexdigest()

        req_headers = dict(headers or {})
        req_headers["X-Amz-Date"] = amz_date
        req_headers["X-Amz-Content-Sha256"] = payload_hash
        req_headers["Authorization"] = (
            f"AWS4-HMAC-SHA256 Credential={self._access_key}/{scope}, SignedHeaders={signed_headers}, Signature={sig}"
        )

        url = f"{self._origin}{raw_path}" + (f"?{canon_query}" if canon_query else "")
        req = urllib.request.Request(url, data=body if method in ("PUT", "POST") else None, headers=req_headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=self._timeout) as resp:
                # 直接返回 resp.headers：它查头名不区分大小写。服务端回的是 Etag 而不是 ETag，
                # 转成普通 dict 以后 ETag 永远取不到，分片上传会带着空 ETag 提交而被拒。
                return resp.read(), resp.headers
        except urllib.error.HTTPError:
            # 应答的状态码交给 _request 决定要不要重试
            raise


def _is_timeout(exc: BaseException) -> bool:
    """判断一个网络错误是不是等太久（连接或者读写超时）。"""
    reason = getattr(exc, "reason", exc)
    return isinstance(reason, socket.timeout) or isinstance(reason, TimeoutError)


def retry_after(value: Optional[str]) -> Optional[float]:
    """读 Retry-After 头，换算成要等的秒数；没有或者看不懂时返回 None。"""
    text = (value or "").strip()
    if not text:
        return None
    try:
        return min(float(int(text)), MAX_RETRY_AFTER)
    except ValueError:
        pass
    try:
        when = email.utils.parsedate_to_datetime(text)
    except (TypeError, ValueError):
        return None
    if when.tzinfo is None:
        when = when.replace(tzinfo=_dt.timezone.utc)
    return max((when - _dt.datetime.now(_dt.timezone.utc)).total_seconds(), 0.0)


def _aws_encode(s: str) -> str:
    return urllib.parse.quote(s, safe="-_.~")


def _iso_utc(value: Optional[str]) -> str:
    """把响应头里的 HTTP 日期（RFC 1123）规范成 ISO-8601 UTC，与列举接口给的时间同一个格式。"""
    text = (value or "").strip()
    if not text:
        return ""
    try:
        parsed = email.utils.parsedate_to_datetime(text)
    except (TypeError, ValueError):
        return text
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=_dt.timezone.utc)
    return parsed.astimezone(_dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def _object_path(bucket: str, key: str) -> str:
    parts = [_aws_encode(p) for p in key.lstrip("/").split("/")]
    return f"/{_aws_encode(bucket)}/{'/'.join(parts)}"


def _canonical_query(q: Dict[str, str]) -> str:
    return "&".join(f"{_aws_encode(k)}={_aws_encode(q[k])}" for k in sorted(q.keys()))


def _sha256_hex(b: bytes) -> str:
    return hashlib.sha256(b).hexdigest()


def _hmac_sha256(key: bytes, msg: str) -> bytes:
    return hmac.new(key, msg.encode("utf-8"), hashlib.sha256).digest()


def _signing_key(secret: str, date_stamp: str, region: str) -> bytes:
    k_date = _hmac_sha256(f"AWS4{secret}".encode("utf-8"), date_stamp)
    k_region = _hmac_sha256(k_date, region)
    k_service = _hmac_sha256(k_region, "s3")
    return _hmac_sha256(k_service, "aws4_request")
