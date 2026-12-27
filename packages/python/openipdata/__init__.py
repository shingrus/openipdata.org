"""Download the openipdata.org MMDB files, read them, or call the JSON API."""

from __future__ import annotations

import hashlib
import http.client
import ipaddress
import json
import os
import re
import secrets
import stat
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
import warnings
from pathlib import Path
from typing import Any, Callable, Dict, Iterable, List, Optional, Sequence, Tuple, Union

import maxminddb

__version__ = "1.0.0"
__all__ = [
    "OpenIPDataError",
    "OpenIPDataWarning",
    "api",
    "api_bulk",
    "default_dir",
    "download",
    "lookup",
    "reload",
]

_FILES = {"geo": "openipdata-org-ip2geo.mmdb", "asn": "openipdata-org-ip2asn.mmdb"}
_RELEASE_URL = "https://github.com/shingrus/openipdata.org/releases/download/latest/"
_RELEASE_API = "https://api.github.com/repos/shingrus/openipdata.org/releases/tags/latest"
_SITE_URL = "https://openipdata.org"
_USER_AGENT = f"openipdata-python/{__version__}"
_MAX_BYTES = 500 * 1024 * 1024
_BULK_MAX = 1000
_API_MAX_BYTES = 64 * 1024 * 1024
# Every MMDB file has this marker near its end.
_MMDB_MARKER = b"\xab\xcd\xefMaxMind.com"

_PathLike = Union[str, "os.PathLike[str]"]


class OpenIPDataError(Exception):
    """Any failure of this package.

    ``status`` is set for an HTTP error answer. ``result`` is set when download()
    partly fails: the results of the files that succeeded.
    """

    def __init__(self, message: str, status: Optional[int] = None) -> None:
        super().__init__(message)
        self.status = status
        self.result: Optional[Dict[str, Dict[str, Any]]] = None


class _Retry(OpenIPDataError):
    """One of the two errors a release being replaced can cause."""


class OpenIPDataWarning(UserWarning):
    """The sha256 check of a download was skipped."""


def default_dir() -> Path:
    """OPENIPDATA_DIR; else %LOCALAPPDATA%\\openipdata on Windows; else
    $XDG_CACHE_HOME/openipdata, else ~/.cache/openipdata."""
    if os.environ.get("OPENIPDATA_DIR"):
        return Path(os.environ["OPENIPDATA_DIR"])
    if os.name == "nt" and os.environ.get("LOCALAPPDATA"):
        return Path(os.environ["LOCALAPPDATA"]) / "openipdata"
    cache = os.environ.get("XDG_CACHE_HOME") or Path.home() / ".cache"
    return Path(cache) / "openipdata"


def _is_local(url: str) -> bool:
    return urllib.parse.urlsplit(url).hostname in ("localhost", "127.0.0.1", "::1")


def _check_url(url: str, redirected: bool = False) -> None:
    # HTTPS only. Plain HTTP is accepted for this machine, and only in a URL the
    # caller passed: never on a redirect hop.
    parts = urllib.parse.urlsplit(url)
    if parts.scheme != "https" and not (parts.scheme == "http" and _is_local(url) and not redirected):
        raise OpenIPDataError(f"refusing a non-HTTPS URL: {parts.scheme}://{parts.netloc}")


class _Redirects(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):  # type: ignore[no-untyped-def]
        try:
            if req.get_method() == "POST":
                raise OpenIPDataError("unexpected redirect", code)
            _check_url(newurl, redirected=True)
        except OpenIPDataError:
            fp.close()
            raise
        return super().redirect_request(req, fp, code, msg, headers, newurl)


def _open(
    url: str,
    timeout: float,
    headers: Optional[Dict[str, str]] = None,
    data: Optional[bytes] = None,
    token: Optional[str] = None,
) -> Any:
    _check_url(url)
    request = urllib.request.Request(url, data=data, headers={"User-Agent": _USER_AGENT, **(headers or {})})
    if token:
        # Unredirected: it goes to this URL only.
        request.add_unredirected_header("Authorization", f"Bearer {token}")
    return urllib.request.build_opener(_Redirects).open(request, timeout=timeout)


def _read_capped(response: Any) -> bytes:
    body = response.read(_API_MAX_BYTES + 1)
    if len(body) > _API_MAX_BYTES:
        raise OpenIPDataError(f"answer is larger than {_API_MAX_BYTES} bytes")
    return body


def _github_token(api_url: str) -> Optional[str]:
    # GITHUB_TOKEN is for api.github.com (and a local stand-in in tests), nothing
    # else. A value that cannot be a token is dropped: http.client would quote it.
    token = os.environ.get("GITHUB_TOKEN", "").strip()
    if not re.fullmatch(r"[\x21-\x7e]+", token):
        return None
    if urllib.parse.urlsplit(api_url).hostname == "api.github.com" or _is_local(api_url):
        return token
    return None


def _release_digests(
    api_url: str, timeout: float, token: Optional[str], on_rejected: Callable[[], None]
) -> Dict[str, str]:
    headers = {"Accept": "application/vnd.github+json"}

    def ask(auth: Optional[str]) -> Any:
        try:
            return _open(api_url, timeout, headers, token=auth)
        except urllib.error.HTTPError as err:
            err.close()  # it holds the connection
            raise

    try:
        response = ask(token)
    except urllib.error.HTTPError as err:
        if err.code != 401 or not token:
            raise
        # A stale token must not cost the check: the release is public.
        on_rejected()
        response = ask(None)
    with response:
        release = json.loads(_read_capped(response))
    assets = release.get("assets") if isinstance(release, dict) else None
    if not isinstance(assets, list):
        raise OpenIPDataError("unexpected release answer")
    digests = {}
    for asset in assets:
        if not isinstance(asset, dict) or not isinstance(asset.get("name"), str):
            continue
        match = re.fullmatch(r"sha256:([0-9a-fA-F]{64})", str(asset.get("digest") or ""))
        if match:
            digests[asset["name"]] = match.group(1).lower()
    return digests


def _file_sha256(path: Path) -> str:
    digest = hashlib.sha256()
    try:
        with path.open("rb") as file:
            for chunk in iter(lambda: file.read(1 << 20), b""):
                digest.update(chunk)
    except OSError as err:
        raise OpenIPDataError(f"cannot read {path}: {err}") from err
    return digest.hexdigest()


def _file_exists(path: Path) -> bool:
    """Whether the file is there; anything else in its place is an error."""
    try:
        mode = path.stat().st_mode
    except FileNotFoundError:
        return False
    except OSError as err:
        raise OpenIPDataError(f"cannot read {path}: {err}") from err
    if not stat.S_ISREG(mode):
        raise OpenIPDataError(f"not a file: {path}")
    return True


def _fetch_file(url: str, path: Path, digest: Optional[str], max_bytes: int, timeout: float) -> None:
    deadline = time.monotonic() + timeout
    tmp = path.with_name(f"{path.name}.{secrets.token_hex(4)}.tmp")
    too_big = f"download is larger than {max_bytes} bytes: {url}"
    try:
        # The socket timeout bounds each wait, the deadline the whole file.
        with _open(url, min(timeout, 60), {"Accept-Encoding": "identity"}) as response:
            length = response.headers.get("Content-Length")
            if length is not None:
                if not re.fullmatch(r"[0-9]+", length):
                    raise OpenIPDataError(f"bad Content-Length: {url}")
                if int(length) > max_bytes:
                    raise OpenIPDataError(too_big)
            sha = hashlib.sha256()
            size = 0
            tail = b""
            with tmp.open("xb") as file:
                while True:
                    chunk = response.read1(1 << 16)
                    if not chunk:
                        break
                    size += len(chunk)
                    if size > max_bytes:
                        raise OpenIPDataError(too_big)
                    if time.monotonic() > deadline:
                        raise OpenIPDataError(f"download timed out: {url}")
                    sha.update(chunk)
                    if digest is None:
                        tail = (tail + chunk)[-128 * 1024 :]
                    file.write(chunk)
        # read1 returns b"" on a cut connection too, so compare the length.
        if length is not None and size != int(length):
            raise OpenIPDataError(f"download is incomplete ({size} of {length} bytes): {url}")
        if digest is not None:
            if sha.hexdigest() != digest:
                raise _Retry(f"sha256 mismatch for {url}: expected {digest}, got {sha.hexdigest()}")
        elif _MMDB_MARKER not in tail:
            raise OpenIPDataError(f"not an MMDB file: {url}")
        os.replace(tmp, path)
    except urllib.error.HTTPError as err:
        err.close()
        kind = _Retry if err.code == 404 else OpenIPDataError
        raise kind(f"download failed: HTTP {err.code} for {url}", err.code) from err
    except (OSError, ValueError, http.client.HTTPException) as err:
        raise OpenIPDataError(f"download of {url} failed: {err}") from err
    finally:
        try:
            tmp.unlink()
        except OSError:
            pass


def _caller_level() -> int:
    """The ``stacklevel`` that points a warning at the first line outside this file."""
    frame, level = sys._getframe(1), 1
    while frame is not None and frame.f_code.co_filename == __file__:
        frame, level = frame.f_back, level + 1
    return level


def download(
    directory: Optional[_PathLike] = None,
    which: Sequence[str] = ("geo", "asn"),
    *,
    force: bool = False,
    base_url: str = _RELEASE_URL,
    api_url: str = _RELEASE_API,
    max_bytes: int = _MAX_BYTES,
    timeout: float = 600,
    on_warning: Optional[Callable[[str], None]] = None,
) -> Dict[str, Dict[str, Any]]:
    """Download the database files ("geo", "asn") from the latest release.

    A file that is already current is left alone, and so is an existing file that
    cannot be checked because the GitHub API does not answer; ``force`` downloads
    in both cases. Returns, per database,
    ``{"path": Path, "updated": bool, "verified": bool}``; ``updated`` is False for
    a current file and for one kept unverified. Every file is tried;
    OpenIPDataError names the ones that failed and has the others in ``result``.
    """
    for kind in which:
        if kind not in _FILES:
            raise OpenIPDataError(f"unknown database: {kind}")
    target = Path(directory) if directory else default_dir()
    try:
        target.mkdir(parents=True, exist_ok=True)
    except OSError as err:
        raise OpenIPDataError(f"cannot create {target}: {err}") from err

    digests: Dict[str, str] = {}
    reason = ""
    token_rejected = False

    def rejected() -> None:
        nonlocal token_rejected
        token_rejected = True
        warn("the GitHub API rejected GITHUB_TOKEN (HTTP 401), asked again without it")

    def refresh() -> bool:
        # False when the API could not be asked; the old digests are then kept.
        nonlocal digests, reason
        try:
            token = None if token_rejected else _github_token(api_url)
            digests = _release_digests(api_url, min(timeout, 30), token, rejected)
        except Exception as err:  # any failure means "cannot verify", said below
            reason = f"the GitHub API is not available: {err}"
            return False
        reason = "the release lists no digest"
        return True

    def warn(message: str) -> None:
        if on_warning:
            on_warning(message)
        else:
            warnings.warn(message, OpenIPDataWarning, stacklevel=_caller_level())

    def one(name: str) -> Dict[str, Any]:
        path = target / name
        url = urllib.parse.urljoin(base_url, name)
        retried = False
        while True:
            digest = digests.get(name)
            if _file_exists(path) and not force:
                if not digest:
                    warn(f"sha256 check skipped, kept the existing file {name} ({reason})")
                    return {"path": path, "updated": False, "verified": False}
                if _file_sha256(path) == digest:
                    return {"path": path, "updated": False, "verified": True}
            if not digest:
                warn(f"sha256 check skipped for {name} ({reason})")
            try:
                _fetch_file(url, path, digest, max_bytes, timeout)
            except _Retry:
                # Once more with fresh digests. Never trade a checked download
                # for an unchecked one.
                if retried or not refresh() or (digest and not digests.get(name)):
                    raise
                retried = True
                continue
            reload()
            return {"path": path, "updated": True, "verified": digest is not None}

    _check_url(base_url)
    refresh()
    result: Dict[str, Dict[str, Any]] = {}
    failed: List[Tuple[str, OpenIPDataError]] = []
    for kind in which:
        try:
            result[kind] = one(_FILES[kind])
        except OpenIPDataError as err:
            failed.append((_FILES[kind], err))
    if failed:
        message = "; ".join(f"{name}: {err}" for name, err in failed)
        error = OpenIPDataError(message, failed[0][1].status)
        error.result = result
        raise error from failed[0][1]
    return result


_readers: Dict[str, Dict[str, Any]] = {}


def reload() -> None:
    """Forget the open readers: the next lookup opens the files again."""
    # Not closed here: another thread may be reading. They close when collected.
    _readers.clear()


def _open_readers(directory: Path) -> Dict[str, Any]:
    key = str(directory)
    found = _readers.get(key)
    if found is None:
        # Windows cannot replace a mapped file, so read it into memory there.
        mode = maxminddb.MODE_MEMORY if os.name == "nt" else maxminddb.MODE_AUTO
        found = {}
        for kind, name in _FILES.items():
            path = directory / name
            try:
                if path.exists():
                    found[kind] = maxminddb.open_database(str(path), mode)
            except (OSError, ValueError, RuntimeError) as err:
                raise OpenIPDataError(f"cannot open {path}: {err}") from err
        if not found:
            raise OpenIPDataError(f"no database files in {directory}; run: openipdata download")
        _readers[key] = found
    return found


def _check_ip(ip: str) -> str:
    # A zone id ("fe80::1%eth0") parses, but is not an address to look up.
    if isinstance(ip, str) and "%" not in ip:
        try:
            ipaddress.ip_address(ip)
            return ip
        except ValueError:
            pass
    raise OpenIPDataError(f"not an IP address: {str(ip)[:64]}")


def lookup(ip: str, directory: Optional[_PathLike] = None) -> Optional[Dict[str, Any]]:
    """Look an address up in the downloaded files.

    Returns the city record (GeoLite2-City layout) with the ASN record under
    ``"asn"``, or None when the address is in neither.
    """
    _check_ip(ip)
    readers = _open_readers(Path(directory) if directory else default_dir())
    place = readers["geo"].get(ip) if "geo" in readers else None
    network = readers["asn"].get(ip) if "asn" in readers else None
    if not place and not network:
        return None
    result = dict(place or {})
    if network:
        result["asn"] = network
    return result


def _api_request(url: str, timeout: float, data: Optional[bytes] = None) -> Any:
    headers = {"Content-Type": "text/plain"} if data is not None else None
    try:
        with _open(url, timeout, headers, data) as response:
            return json.loads(_read_capped(response))
    except urllib.error.HTTPError as err:
        message = f"API error: HTTP {err.code}"
        try:
            message += f": {json.loads(_read_capped(err))['error']}"
        except (ValueError, KeyError, TypeError, OSError, OpenIPDataError, http.client.HTTPException):
            pass
        err.close()
        raise OpenIPDataError(message, err.code) from err
    except (OSError, ValueError, http.client.HTTPException) as err:
        raise OpenIPDataError(f"API error: {err}") from err


def api(ip: str, *, base_url: str = _SITE_URL, timeout: float = 30) -> Dict[str, Any]:
    """Ask openipdata.org about one address. Unknown values are absent."""
    return _api_request(f"{base_url}/json/{_check_ip(ip)}", timeout)


def api_bulk(ips: Iterable[str], *, base_url: str = _SITE_URL, timeout: float = 30) -> List[Dict[str, Any]]:
    """Ask openipdata.org about up to 1000 addresses, answered in order."""
    if isinstance(ips, str):
        raise OpenIPDataError("api_bulk takes a list of addresses")
    items = list(ips)
    if len(items) > _BULK_MAX:
        raise OpenIPDataError(f"at most {_BULK_MAX} addresses in one call")
    if not items:
        return []
    body = "\n".join(_check_ip(ip) for ip in items).encode("ascii")
    return _api_request(f"{base_url}/json", timeout, body)
