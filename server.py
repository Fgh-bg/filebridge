#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
FileBridge —— 电脑 ⇄ 手机 局域网互传

零第三方依赖的 HTTP 服务：
  · 大文件分片上传（4 MB / 片，可续传）
  · 支持 HTTP Range 的流式下载（视频可拖进度条）
  · 文件列表 / 预览 / 删除
  · 局域网地址自动探测 + 二维码

用法：
    python3 server.py [--port 8899]
"""

import argparse
import base64
import hmac
import secrets
import io
import json
import mimetypes
import os
import re
import shutil
import socket
import struct
import subprocess
import sys
import threading
import time
from datetime import datetime
import urllib.parse
import zlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

ROOT = Path(__file__).resolve().parent
STATIC = ROOT / "static"
DATA = ROOT / "data"
TMP = ROOT / ".tmp"

DEFAULT_PORT = 8899
CHUNK = 4 * 1024 * 1024          # 前端分片大小，仅用于展示/校验
MAX_NAME = 180                   # 文件名最大长度（字节数近似）
STALE_SECONDS = 24 * 3600        # 临时分片多久没动就清掉
START_TS = time.time()

# ---- 访问 PIN ----
# 程序启动时如果没有指定，就用文件里存的；没有就随机生成并记住。
PIN = os.environ.get("FILEBRIDGE_PIN", "")
AUTH_TOKEN = ""
_AUTH_LOCK = threading.Lock()
_AUTH_TRIES = {}

# 不用登录就能看的东西：登录页本身、图标、清单
PUBLIC_PATHS = {
    "/", "/index.html", "/manifest.webmanifest", "/favicon.ico", "/favicon.png",
    "/icon-192.png", "/icon-512.png", "/apple-touch-icon.png", "/api/login",
}


def is_public(path: str) -> bool:
    return path in PUBLIC_PATHS or path.startswith("/static/")


def load_or_create_pin(folder: Path) -> str:
    f = folder / ".pin"
    try:
        saved = f.read_text(encoding="utf-8").strip()
        if 4 <= len(saved) <= 16:
            return saved
    except OSError:
        pass
    fresh = "%06d" % secrets.randbelow(1000000)
    try:
        f.write_text(fresh + "\n", encoding="utf-8")
        os.chmod(f, 0o600)
    except OSError:
        pass
    return fresh

# ---------------------------------------------------------------------------
# MIME 补全（macOS 的 mimetypes 对部分新格式不认识）
# ---------------------------------------------------------------------------
EXTRA_MIME = {
    ".heic": "image/heic",
    ".heif": "image/heif",
    ".webp": "image/webp",
    ".avif": "image/avif",
    ".mkv": "video/x-matroska",
    ".mov": "video/quicktime",
    ".m4v": "video/x-m4v",
    ".ts": "video/mp2t",
    ".flac": "audio/flac",
    ".m4a": "audio/mp4",
    ".opus": "audio/ogg",
    ".apk": "application/vnd.android.package-archive",
    ".ipa": "application/octet-stream",
    ".7z": "application/x-7z-compressed",
    ".rar": "application/vnd.rar",
    ".md": "text/markdown; charset=utf-8",
    ".log": "text/plain; charset=utf-8",
}

IMAGE_EXT = {".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp", ".svg",
             ".heic", ".heif", ".avif", ".tif", ".tiff", ".ico"}
VIDEO_EXT = {".mp4", ".mov", ".m4v", ".webm", ".mkv", ".avi", ".wmv", ".flv",
             ".3gp", ".ts", ".mpeg", ".mpg"}
AUDIO_EXT = {".mp3", ".m4a", ".wav", ".flac", ".aac", ".ogg", ".opus", ".wma"}
TEXT_EXT = {".txt", ".md", ".log", ".json", ".csv", ".xml", ".yml", ".yaml",
            ".py", ".js", ".ts", ".html", ".css", ".sh", ".ini", ".conf"}


def mime_of(path: Path) -> str:
    ext = path.suffix.lower()
    if ext in EXTRA_MIME:
        return EXTRA_MIME[ext]
    guess, _ = mimetypes.guess_type(path.name)
    return guess or "application/octet-stream"


def kind_of(path: Path) -> str:
    ext = path.suffix.lower()
    if ext in IMAGE_EXT:
        return "image"
    if ext in VIDEO_EXT:
        return "video"
    if ext in AUDIO_EXT:
        return "audio"
    if ext in TEXT_EXT:
        return "text"
    return "file"


# ---------------------------------------------------------------------------
# 文件名安全
# ---------------------------------------------------------------------------
_CTRL = re.compile(r"[\x00-\x1f\x7f]")


def safe_name(raw: str) -> str:
    """把任意输入压成一个安全的单层文件名。"""
    if not raw:
        return "unnamed"
    name = urllib.parse.unquote(raw)
    name = name.replace("\\", "/").split("/")[-1]
    name = _CTRL.sub("", name).strip()
    name = name.strip(". ") or "unnamed"
    if name in (".", ".."):
        name = "unnamed"
    # 按字节截断，保留扩展名
    if len(name.encode("utf-8")) > MAX_NAME:
        p = Path(name)
        stem, suf = p.stem, p.suffix
        while len((stem + suf).encode("utf-8")) > MAX_NAME and len(stem) > 1:
            stem = stem[:-1]
        name = stem + suf
    return name


def unique_path(folder: Path, name: str) -> Path:
    target = folder / name
    if not target.exists():
        return target
    p = Path(name)
    stem, suf = p.stem, p.suffix
    i = 1
    while True:
        cand = folder / f"{stem} ({i}){suf}"
        if not cand.exists():
            return cand
        i += 1


def inside(base: Path, target: Path) -> bool:
    try:
        target.resolve().relative_to(base.resolve())
        return True
    except ValueError:
        return False


# ---------------------------------------------------------------------------
# 局域网地址探测
# ---------------------------------------------------------------------------
_VIRTUAL_IFACE = re.compile(
    r"^(lo\d*|utun\d*|llw\d*|awdl\d*|bridge\d*|vnic\d*|vmnet\d*|docker\d*|veth\d*|anpi\d*|ap\d*)$"
)


def _iface_ips():
    """解析 ifconfig，拿到 [(网卡名, IPv4)]（macOS / Linux 都够用）。"""
    pairs = []
    try:
        raw = subprocess.run(["ifconfig"], capture_output=True, text=True,
                             timeout=3, errors="ignore").stdout
    except Exception:                                # noqa: BLE001
        return pairs
    iface = ""
    for line in raw.splitlines():
        if not line.strip():
            continue
        if not line[0].isspace():
            iface = line.split(":")[0].strip()
            continue
        s = line.strip()
        if s.startswith("inet ") and len(s.split()) >= 2:
            pairs.append((iface, s.split()[1]))
    return pairs


def local_ips():
    ips = []

    def add(ip):
        if ip and not ip.startswith("127.") and ip not in ips:
            ips.append(ip)

    # 1) 默认路由网卡上的地址最可信
    for probe in ("8.8.8.8", "1.1.1.1", "223.5.5.5"):
        try:
            s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
            s.settimeout(0.3)
            s.connect((probe, 80))
            add(s.getsockname()[0])
            s.close()
            break
        except OSError:
            pass

    # 2) ifconfig：排除 bridge / vnic / utun 之类（Parallels、Docker、VPN）
    for iface, ip in _iface_ips():
        if not _VIRTUAL_IFACE.match(iface):
            add(ip)

    # 3) 兜底：主机名解析
    if not ips:
        try:
            for info in socket.getaddrinfo(socket.gethostname(), None, socket.AF_INET):
                add(info[4][0])
        except OSError:
            pass
        try:
            add(socket.gethostbyname(socket.gethostname()))
        except OSError:
            pass

    def rank(ip):
        if ip.startswith("192.168."):
            return 0
        if ip.startswith("10."):
            return 1
        if ip.startswith("172."):
            return 2
        return 3

    ips.sort(key=rank)
    return ips


def qr_data_url(text: str):
    """用 segno 生成二维码（SVG → base64 data URL）。缺库就返回 None。"""
    try:
        import segno
    except ImportError:
        return None
    try:
        qr = segno.make(text, error="m", micro=False)
        buf = io.BytesIO()
        qr.save(buf, kind="svg", scale=1, border=2,
                dark="#0b1220", light="#ffffff", svgclass=None,
                lineclass=None, xmldecl=False)
        raw = buf.getvalue()
        return "data:image/svg+xml;base64," + base64.b64encode(raw).decode()
    except Exception:
        return None


# ---------------------------------------------------------------------------
# Bonjour 主机名（免 IP：http://<名字>.local:端口）
# ---------------------------------------------------------------------------
_HOSTNAME_CACHE = {"v": None, "t": 0.0}


def local_hostname() -> str:
    """尽量拿到局域网里能被 mDNS 解析的本机名（不含 .local）。"""
    now = time.time()
    if _HOSTNAME_CACHE["v"] and now - _HOSTNAME_CACHE["t"] < 300:
        return _HOSTNAME_CACHE["v"]
    name = ""
    # macOS 的 Bonjour 名字
    try:
        out = subprocess.run(["scutil", "--get", "LocalHostName"],
                             capture_output=True, text=True, timeout=3)
        name = (out.stdout or "").strip()
    except Exception:                                # noqa: BLE001
        name = ""
    if not name:
        try:
            name = socket.gethostname().split(".")[0]
        except OSError:
            name = "localhost"
    # 去掉非 ASCII / 空格，防止 URL 出问题
    cleaned = re.sub(r"[^0-9A-Za-z-]", "-", name).strip("-") or "localhost"
    _HOSTNAME_CACHE.update(v=cleaned, t=now)
    return cleaned


# ---------------------------------------------------------------------------
# 主屏幕图标（纯标准库手写 PNG，免 Pillow）
# ---------------------------------------------------------------------------
ICON_DIR = ROOT / ".icons"


def _png(width, height, rgba: bytearray) -> bytes:
    raw = bytearray()
    stride = width * 4
    for y in range(height):
        raw.append(0)                                  # filter: none
        raw += rgba[y * stride:(y + 1) * stride]

    def chunk(tag: bytes, data: bytes) -> bytes:
        return (struct.pack(">I", len(data)) + tag + data +
                struct.pack(">I", zlib.crc32(tag + data) & 0xFFFFFFFF))

    ihdr = struct.pack(">IIBBBBB", width, height, 8, 6, 0, 0, 0)
    return (b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", ihdr) +
            chunk(b"IDAT", zlib.compress(bytes(raw), 9)) + chunk(b"IEND", b""))


def _in_tri(px, py, ax, ay, bx, by, cx, cy) -> bool:
    d1 = (px - bx) * (ay - by) - (ax - bx) * (py - by)
    d2 = (px - cx) * (by - cy) - (bx - cx) * (py - cy)
    d3 = (px - ax) * (cy - ay) - (cx - ax) * (py - ay)
    neg = (d1 < 0) or (d2 < 0) or (d3 < 0)
    pos = (d1 > 0) or (d2 > 0) or (d3 > 0)
    return not (neg and pos)


def make_icon(size: int) -> bytes:
    """深蓝渐变底 + 青色双向箭头。"""
    px = bytearray(size * size * 4)
    S = float(size)

    # 形状（归一化坐标）
    bar1 = (0.20, 0.33, 0.68, 0.425)
    tri1 = (0.86, 0.3775, 0.655, 0.245, 0.655, 0.510)
    bar2 = (0.32, 0.575, 0.80, 0.67)
    tri2 = (0.14, 0.6225, 0.345, 0.490, 0.345, 0.755)

    for y in range(size):
        ny = y / S
        for x in range(size):
            nx = x / S
            t = (nx * 0.55 + ny * 0.45)

            # 背景：深蓝 → 藏青渐变 + 左上角微光
            glow = max(0.0, 1.0 - ((nx - 0.12) ** 2 + (ny - 0.10) ** 2) ** 0.5)
            r = int(9 + 22 * t + 10 * glow)
            g = int(16 + 30 * t + 16 * glow)
            b = int(30 + 52 * t + 26 * glow)

            # 箭头
            on = False
            if bar1[0] <= nx <= bar1[2] and bar1[1] <= ny <= bar1[3]:
                on = True
            elif _in_tri(nx, ny, *tri1):
                on = True
            elif bar2[0] <= nx <= bar2[2] and bar2[1] <= ny <= bar2[3]:
                on = True
            elif _in_tri(nx, ny, *tri2):
                on = True

            if on:
                # 青色 → 紫色渐变
                k = min(1.0, max(0.0, (nx - 0.1) / 0.8))
                r = int(34 + (167 - 34) * k)
                g = int(211 + (139 - 211) * k)
                b = int(238 + (250 - 238) * k)

            i = (y * size + x) * 4
            px[i] = r
            px[i + 1] = g
            px[i + 2] = b
            px[i + 3] = 255

    return _png(size, size, px)


def icon_bytes(size: int) -> bytes:
    ICON_DIR.mkdir(parents=True, exist_ok=True)
    p = ICON_DIR / f"icon-{size}.png"
    if p.is_file() and p.stat().st_size > 0:
        return p.read_bytes()
    data = make_icon(size)
    p.write_bytes(data)
    return data


# ---------------------------------------------------------------------------
# 请求处理
# ---------------------------------------------------------------------------
# ---------------- 上传历史 ----------------
# 每次上传完成记一条，存 data/.history.jsonl。
# 记录文件超过 10MB 就只留最近 HIST_KEEP 条。

hist_lock = threading.Lock()
HIST_KEEP = 800
HIST_MAX = 10 * 1024 * 1024


def hist_path():
    return DATA / ".history.jsonl"


def record_history(name, size, ip):
    entry = {
        "name": name,
        "size": int(size),
        "time": datetime.now().astimezone().isoformat(timespec="seconds"),
        "ip": ip,
    }
    with hist_lock:
        try:
            with hist_path().open("a", encoding="utf-8") as f:
                f.write(json.dumps(entry, ensure_ascii=False) + "\n")
        except OSError:
            return
        try:
            p = hist_path()
            if p.stat().st_size > HIST_MAX:
                lines = p.read_text(encoding="utf-8").splitlines()
                p.write_text("\n".join(lines[-HIST_KEEP:]) + "\n", encoding="utf-8")
        except OSError:
            pass


def read_history(limit):
    with hist_lock:
        try:
            lines = hist_path().read_text(encoding="utf-8").splitlines()
        except OSError:
            return []
    out = []
    for ln in lines:
        ln = ln.strip()
        if not ln:
            continue
        try:
            out.append(json.loads(ln))
        except ValueError:
            continue
    out.reverse()
    return out[:limit] if limit > 0 else out


class Handler(BaseHTTPRequestHandler):
    server_version = "FileBridge/1.0"
    protocol_version = "HTTP/1.1"

    # ---------------- 基础工具 ----------------
    def log_message(self, fmt, *args):
        sys.stderr.write("[%s] %s\n" % (time.strftime("%H:%M:%S"), fmt % args))

    def _send(self, code, body=b"", ctype="text/plain; charset=utf-8", extra=None,
              cache="no-store"):
        if isinstance(body, str):
            body = body.encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", cache)
        for k, v in (extra or {}).items():
            self.send_header(k, v)
        self.end_headers()
        if self.command != "HEAD" and body:
            try:
                self.wfile.write(body)
            except (BrokenPipeError, ConnectionResetError):
                pass

    def _json(self, obj, code=200):
        self._send(code, json.dumps(obj, ensure_ascii=False),
                   "application/json; charset=utf-8")

    def _error(self, code, msg):
        self._json({"ok": False, "error": msg}, code)

    def _query(self):
        parsed = urllib.parse.urlsplit(self.path)
        return parsed.path, dict(urllib.parse.parse_qsl(parsed.query, keep_blank_values=True))

    def _read_body(self, limit=64 * 1024 * 1024):
        n = int(self.headers.get("Content-Length") or 0)
        if n <= 0:
            return b""
        if n > limit:
            raise ValueError("body too large")
        remaining = n
        chunks = []
        while remaining > 0:
            piece = self.rfile.read(min(remaining, 1024 * 1024))
            if not piece:
                break
            chunks.append(piece)
            remaining -= len(piece)
        return b"".join(chunks)

    # ---------------- 认证 ----------------
    def _authed(self) -> bool:
        if not PIN:
            return True
        raw = self.headers.get("Cookie") or ""
        for part in raw.split(";"):
            k, _, v = part.strip().partition("=")
            if k == "fb_auth":
                with _AUTH_LOCK:
                    return bool(AUTH_TOKEN) and hmac.compare_digest(v, AUTH_TOKEN)
        return False


# ---------------- 路由 ----------------
    def do_GET(self):
        path, q = self._query()
        if not is_public(path) and not self._authed():
            return self._error(401, "需要 PIN")
        if path == "/" or path == "/index.html":
            return self._serve_static("index.html")
        if path.startswith("/static/"):
            return self._serve_static(path[len("/static/"):])
        if path == "/api/info":
            return self._api_info()
        if path == "/api/list":
            return self._api_list()
        if path == "/api/history":
            return self._api_history(q)
        if path == "/manifest.webmanifest":
            return self._serve_manifest()
        if path in ("/icon-192.png", "/icon-512.png", "/apple-touch-icon.png", "/favicon.png"):
            return self._serve_icon(path)
        if path.startswith("/files/"):
            return self._serve_data(path[len("/files/"):], attachment=False)
        if path.startswith("/download/"):
            return self._serve_data(path[len("/download/"):], attachment=True)
        if path == "/favicon.ico":
            return self._send(204, b"")
        return self._error(404, "not found")

    def do_HEAD(self):
        return self.do_GET()

    def do_POST(self):
        path, q = self._query()
        if not is_public(path) and not self._authed():
            return self._error(401, "需要 PIN")
        try:
            if path == "/api/login":
                return self._api_login()
            if path == "/api/upload":
                return self._api_upload(q)
            if path == "/api/finish":
                return self._api_finish(q)
            if path == "/api/abort":
                return self._api_abort(q)
            if path == "/api/delete":
                return self._api_delete()
        except ValueError as e:
            return self._error(400, str(e))
        except Exception as e:                       # noqa: BLE001
            return self._error(500, f"{type(e).__name__}: {e}")
        return self._error(404, "not found")

    # ---------------- 静态资源 ----------------
    def _serve_static(self, rel):
        target = (STATIC / rel).resolve()
        if not inside(STATIC, target) or not target.is_file():
            return self._error(404, "not found")
        body = target.read_bytes()
        ctype = mime_of(target)
        if target.suffix == ".html":
            ctype = "text/html; charset=utf-8"
        elif target.suffix in (".js", ".mjs"):
            ctype = "application/javascript; charset=utf-8"
        elif target.suffix == ".css":
            ctype = "text/css; charset=utf-8"
        self._send(200, body, ctype)

    def _serve_manifest(self):
        port = self.server.server_address[1]
        manifest = {
            "name": "FileBridge 互传",
            "short_name": "互传",
            "description": "手机 ⇄ 电脑 局域网文件互传",
            "start_url": "/",
            "scope": "/",
            "display": "standalone",
            "orientation": "any",
            "background_color": "#070b12",
            "theme_color": "#070b12",
            "icons": [
                {"src": "/icon-192.png", "sizes": "192x192", "type": "image/png", "purpose": "any"},
                {"src": "/icon-512.png", "sizes": "512x512", "type": "image/png", "purpose": "any"},
                {"src": "/icon-512.png", "sizes": "512x512", "type": "image/png", "purpose": "maskable"},
            ],
        }
        self._send(200, json.dumps(manifest, ensure_ascii=False),
                   "application/manifest+json; charset=utf-8",
                   cache="public, max-age=3600")

    def _serve_icon(self, path):
        if "192" in path:
            size = 192
        elif "apple" in path:
            size = 180
        elif "favicon" in path:
            size = 64
        else:
            size = 512
        try:
            data = icon_bytes(size)
        except Exception as e:                       # noqa: BLE001
            return self._error(500, f"icon: {e}")
        self._send(200, data, "image/png", cache="public, max-age=604800")
    def _serve_data(self, raw_name, attachment):
        name = safe_name(raw_name)
        target = (DATA / name)
        if not inside(DATA, target) or not target.is_file():
            return self._error(404, "file not found")

        size = target.stat().st_size
        ctype = mime_of(target)
        if attachment:
            ctype = "application/octet-stream"

        disp = "attachment" if attachment else "inline"
        quoted = urllib.parse.quote(name, safe="")
        # RFC 5987：中文文件名
        disposition = (
            f"{disp}; filename=\"{re.sub(r'[^\x20-\x7e]', '_', name)}\"; "
            f"filename*=UTF-8''{quoted}"
        )

        range_header = self.headers.get("Range")
        start, end = 0, size - 1
        partial = False

        if range_header:
            m = re.match(r"bytes=(\d*)-(\d*)", range_header.strip())
            if m:
                g1, g2 = m.group(1), m.group(2)
                if g1 == "" and g2 != "":
                    start = max(0, size - int(g2))
                    end = size - 1
                elif g1 != "":
                    start = int(g1)
                    end = int(g2) if g2 else size - 1
                if start > end or start >= size:
                    self.send_response(416)
                    self.send_header("Content-Range", f"bytes */{size}")
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                    return
                end = min(end, size - 1)
                partial = True

        length = end - start + 1
        self.send_response(206 if partial else 200)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(length))
        self.send_header("Accept-Ranges", "bytes")
        self.send_header("Content-Disposition", disposition)
        self.send_header("Cache-Control", "no-store")
        if partial:
            self.send_header("Content-Range", f"bytes {start}-{end}/{size}")
        self.end_headers()

        if self.command == "HEAD":
            return
        try:
            with open(target, "rb") as f:
                f.seek(start)
                left = length
                while left > 0:
                    buf = f.read(min(left, 256 * 1024))
                    if not buf:
                        break
                    self.wfile.write(buf)
                    left -= len(buf)
        except (BrokenPipeError, ConnectionResetError):
            pass

    # ---------------- API ----------------
    def _api_login(self):
        global AUTH_TOKEN
        ip = self.client_address[0]
        now = time.time()
        # 同一个 IP 每分钟最多试 10 次，防暴力猜
        window = _AUTH_TRIES.setdefault(ip, [])
        window[:] = [t for t in window if now - t < 60]
        if len(window) >= 10:
            return self._error(429, "试太多次了，等一分钟")
        window.append(now)

        try:
            body = json.loads((self._read_body(4096) or b"{}").decode("utf-8"))
            supplied = str(body.get("pin", "")).strip()
        except Exception:                            # noqa: BLE001
            return self._error(400, "格式不对")
        if not supplied.isascii():
            return self._error(401, "PIN 不对")
        if not PIN or not hmac.compare_digest(supplied, PIN):
            time.sleep(0.4)
            return self._error(401, "PIN 不对")
        AUTH_TOKEN = secrets.token_hex(24)
        with _AUTH_LOCK:
            tok = AUTH_TOKEN
        self._send(
            200, json.dumps({"ok": True}), "application/json; charset=utf-8",
            extra={"Set-Cookie": "fb_auth=%s; Path=/; HttpOnly; SameSite=Strict; Max-Age=2592000" % tok},
        )

    def _api_info(self):
        ips = local_ips()
        port = self.server.server_address[1]
        host = local_hostname()
        mdns = f"http://{host}.local:{port}"
        urls = [f"http://{ip}:{port}" for ip in ips]
        current = None
        raw_host = (self.headers.get("Host") or "").strip()
        if raw_host:
            current = f"http://{raw_host}"

        # 二维码优先放 .local（IP 变了也能用），手机 mDNS 不通时还有下面的 IP 备选
        primary = mdns
        self._json({
            "ok": True,
            "port": port,
            "host": host,
            "mdns": mdns,
            "ips": ips,
            "urls": urls,
            "all": [mdns] + urls,
            "current": current,
            "primary": primary,
            "qr": qr_data_url(primary),
            "started": int(START_TS),
        })

    def _api_history(self, q):
        try:
            limit = int(q.get("limit", "100"))
        except ValueError:
            limit = 100
        limit = max(1, min(limit, 1000))
        items = read_history(limit)
        return self._json({"ok": True, "items": items, "total": len(items)})

    def _api_list(self):
        items = []
        for p in DATA.iterdir():
            if not p.is_file() or p.name.startswith("."):
                continue
            st = p.stat()
            items.append({
                "name": p.name,
                "size": st.st_size,
                "mtime": st.st_mtime,
                "kind": kind_of(p),
                "mime": mime_of(p),
            })
        items.sort(key=lambda x: x["mtime"], reverse=True)
        self._json({"ok": True, "files": items,
                    "total": sum(i["size"] for i in items),
                    "count": len(items)})

    def _api_upload(self, q):
        """接收一个分片：?id=..&name=..&offset=..&size=..
        body 是原始二进制。用 pwrite 落盘，支持并发分片。"""
        upload_id = re.sub(r"[^0-9a-zA-Z_-]", "", q.get("id", ""))[:64]
        if not upload_id:
            return self._error(400, "missing upload id")
        name = safe_name(q.get("name", ""))
        offset = int(q.get("offset") or 0)
        total = int(q.get("size") or 0)
        if offset < 0 or total < 0:
            return self._error(400, "bad offset/size")

        body = self._read_body(limit=32 * 1024 * 1024)
        if total and offset + len(body) > total:
            return self._error(400, "chunk exceeds declared size")

        part = TMP / f"{upload_id}.part"
        meta = TMP / f"{upload_id}.json"
        # 记录元信息，finish 时用
        if offset == 0:
            meta.write_text(json.dumps({"name": name, "size": total,
                                        "created": time.time()}, ensure_ascii=False),
                            encoding="utf-8")
        fd = os.open(part, os.O_RDWR | os.O_CREAT, 0o644)
        try:
            written = 0
            while written < len(body):
                written += os.pwrite(fd, body[written:], offset + written)
        finally:
            os.close(fd)

        received = part.stat().st_size
        self._json({"ok": True, "received": received, "offset": offset,
                    "len": len(body)})

    def _api_finish(self, q):
        upload_id = re.sub(r"[^0-9a-zA-Z_-]", "", q.get("id", ""))[:64]
        if not upload_id:
            return self._error(400, "missing upload id")
        part = TMP / f"{upload_id}.part"
        meta_p = TMP / f"{upload_id}.json"
        if not part.is_file():
            return self._error(404, "no such upload session")

        meta = {}
        if meta_p.is_file():
            try:
                meta = json.loads(meta_p.read_text(encoding="utf-8"))
            except Exception:                        # noqa: BLE001
                meta = {}

        name = safe_name(q.get("name") or meta.get("name") or "unnamed")
        expect = int(q.get("size") or meta.get("size") or 0)
        actual = part.stat().st_size

        if expect and actual != expect:
            return self._json({
                "ok": False,
                "error": f"size mismatch: got {actual}, expected {expect}",
                "received": actual, "expected": expect,
            }, 409)

        if actual == 0:
            part.unlink(missing_ok=True)
            meta_p.unlink(missing_ok=True)
            return self._error(400, "empty upload")

        final = unique_path(DATA, name)
        shutil.move(str(part), str(final))
        meta_p.unlink(missing_ok=True)

        st = final.stat()
        record_history(final.name, st.st_size, self.client_address[0])
        self._json({
            "ok": True,
            "name": final.name,
            "size": st.st_size,
            "kind": kind_of(final),
        })

    def _api_abort(self, q):
        upload_id = re.sub(r"[^0-9a-zA-Z_-]", "", q.get("id", ""))[:64]
        if upload_id:
            (TMP / f"{upload_id}.part").unlink(missing_ok=True)
            (TMP / f"{upload_id}.json").unlink(missing_ok=True)
        self._json({"ok": True})

    def _api_delete(self):
        body = self._read_body(limit=1024 * 1024)
        try:
            payload = json.loads(body.decode("utf-8") or "{}")
        except Exception:                            # noqa: BLE001
            payload = {}
        name = safe_name(payload.get("name", ""))
        target = DATA / name
        if not inside(DATA, target) or not target.is_file():
            return self._error(404, "file not found")
        target.unlink()
        self._json({"ok": True, "name": name})


# ---------------------------------------------------------------------------
# 启动
# ---------------------------------------------------------------------------
def cleanup_stale():
    now = time.time()
    removed = 0
    for p in TMP.glob("*"):
        try:
            if p.is_file() and now - p.stat().st_mtime > STALE_SECONDS:
                p.unlink()
                removed += 1
        except OSError:
            pass
    return removed


def banner(port):
    ips = local_ips()
    host = local_hostname()
    lines = [
        "",
        "  ┌───────────────────────────────────────────────────┐",
        "  │   FileBridge  ·  手机 ⇄ 电脑 互传                 │",
        "  └───────────────────────────────────────────────────┘",
        "",
        f"  电脑本机打开 :  http://127.0.0.1:{port}",
        f"  手机免 IP 开 :  http://{host}.local:{port}",
        "                   ↑ 手机浏览器收藏这个，加主屏幕，以后点图标就能用",
    ]
    for ip in ips:
        lines.append(f"  局域网 IP    :  http://{ip}:{port}")
    lines += [
        "",
        f"  .local 解析不了就改用上面的 IP（部分安卓 / 访客 Wi-Fi 会挡 mDNS）",
        f"  访问 PIN     :  {PIN}",
        f"                 ↑ 手机打开网页后输这个",
        f"  文件存放目录 :  {DATA}",
        "  停止服务     :  Ctrl + C",
        "",
    ]
    print("\n".join(lines), flush=True)


def main():
    global DATA, TMP
    ap = argparse.ArgumentParser(description="FileBridge 手机⇄电脑局域网互传")
    ap.add_argument("--port", type=int, default=DEFAULT_PORT)
    ap.add_argument("--host", default="0.0.0.0")
    ap.add_argument("--data", default=str(DATA), help="文件存放目录")
    args = ap.parse_args()

    DATA = Path(args.data).expanduser().resolve()
    TMP = ROOT / ".tmp"
    DATA.mkdir(parents=True, exist_ok=True)
    TMP.mkdir(parents=True, exist_ok=True)

    global PIN
    if PIN in ("off", "none"):
        PIN = ""
    elif not PIN:
        PIN = load_or_create_pin(DATA)

    n = cleanup_stale()
    if n:
        print(f"[i] 清理了 {n} 个过期临时分片", flush=True)

    # segno 允许放在 ./.pylib
    pylib = ROOT / ".pylib"
    if pylib.is_dir() and str(pylib) not in sys.path:
        sys.path.insert(0, str(pylib))

    ThreadingHTTPServer.allow_reuse_address = True
    httpd = ThreadingHTTPServer((args.host, args.port), Handler)
    httpd.daemon_threads = True

    # 预热主屏幕图标，别让第一次打开页面卡住
    try:
        icon_bytes(512)
        icon_bytes(180)
    except Exception as e:                           # noqa: BLE001
        print(f"[!] 图标生成失败（不影响传文件）：{e}", flush=True)

    banner(args.port)
    try:
        httpd.serve_forever()
    except KeyboardInterrupt:
        print("\n[bye] 已停止", flush=True)
    finally:
        httpd.server_close()


if __name__ == "__main__":
    main()
