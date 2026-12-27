import contextlib
import hashlib
import io
import json
import shutil
import threading
import warnings
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import pytest

import openipdata
from openipdata.__main__ import main

FIXTURES = Path(__file__).parent / "fixtures"
GEO_DATA = (FIXTURES / "lookup-geo.mmdb").read_bytes()
ASN_DATA = (FIXTURES / "lookup-asn.mmdb").read_bytes()
GEO = "openipdata-org-ip2geo.mmdb"
ASN = "openipdata-org-ip2asn.mmdb"


def sha(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


class Release:
    api_status = 200
    api_body = None
    geo = GEO_DATA
    geo_digest = sha(GEO_DATA)
    first_digest = None
    redirect = None
    chunked = False
    truncate = False
    miss_once = False
    length = None
    pieces = 1
    stale_token = False

    def __init__(self):
        self.requests = []
        self.auth = []

    def count(self, path):
        return sum(r[0] == path for r in self.requests)


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def reply(self, status, data, headers=None, length=True):
        self.send_response(status)
        for key, value in (headers or {}).items():
            self.send_header(key, value)
        if length:
            self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def record(self, body=b""):
        self.server.release.requests.append((self.path, body, self.headers["User-Agent"]))
        self.server.release.auth.append(self.headers["Authorization"])

    def do_GET(self):
        release = self.server.release
        self.record()
        if self.path == "/api":
            digest = release.geo_digest
            if release.first_digest and release.count("/api") == 1:
                digest = release.first_digest
            assets = [{"name": GEO, "digest": digest}, {"name": ASN, "digest": sha(ASN_DATA)}]
            body = release.api_body
            status = 401 if release.stale_token and self.headers["Authorization"] else release.api_status
            self.reply(status, json.dumps({"assets": assets}).encode() if body is None else body)
        elif self.path.startswith("/dl/"):
            data = release.geo if self.path.endswith(GEO) else ASN_DATA
            if release.redirect:
                self.reply(302, b"", {"Location": release.redirect + self.path[4:]})
            elif release.miss_once and release.count(self.path) == 1:
                self.reply(404, b"")
            elif release.truncate:
                self.reply(200, data, {"Content-Length": str(len(data) + 100)}, length=False)
            elif release.length:
                self.reply(200, data, {"Content-Length": release.length}, length=False)
            elif release.chunked:
                self.reply(200, data, length=False)
            else:
                self.send_response(200)
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                step = -(-len(data) // release.pieces)
                for at in range(0, len(data), step):
                    self.wfile.write(data[at : at + step])
                    self.wfile.flush()
        elif self.path == "/json/10.0.0.1":
            self.reply(400, b'{"ip":"10.0.0.1","error":"not a public address"}')
        elif self.path == "/huge/json/8.8.8.8":
            self.send_response(200)
            self.end_headers()
            try:
                for _ in range(65):
                    self.wfile.write(b" " * (1 << 20))
                self.wfile.write(b"{}")
            except OSError:
                pass  # the client stops reading
        elif self.path.startswith("/json/"):
            self.reply(200, json.dumps({"ip": self.path[6:], "asn": 64500}).encode())
        else:
            self.reply(404, b"")

    def do_POST(self):
        body = self.rfile.read(int(self.headers["Content-Length"]))
        self.record(body)
        if self.path == "/moved/json":
            self.reply(307, b"", {"Location": "/json"})
            return
        self.reply(200, json.dumps([{"ip": ip} for ip in body.decode().split("\n")]).encode())


@pytest.fixture(autouse=True)
def no_token(monkeypatch):
    monkeypatch.delenv("GITHUB_TOKEN", raising=False)


@pytest.fixture
def server():
    httpd = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    httpd.release = Release()
    threading.Thread(target=httpd.serve_forever, args=(0.01,), daemon=True).start()
    httpd.origin = f"http://127.0.0.1:{httpd.server_address[1]}"
    openipdata.reload()
    yield httpd
    httpd.shutdown()
    httpd.server_close()


@pytest.fixture
def published(tmp_path):
    """The fixtures under the published names."""
    target = tmp_path / "published"
    target.mkdir()
    shutil.copy(FIXTURES / "lookup-geo.mmdb", target / GEO)
    shutil.copy(FIXTURES / "lookup-asn.mmdb", target / ASN)
    openipdata.reload()
    return target


def get(server, directory, **kwargs):
    return openipdata.download(directory, base_url=f"{server.origin}/dl/", api_url=f"{server.origin}/api", **kwargs)


def test_digest_match(server, tmp_path):
    result = get(server, tmp_path)
    assert result["geo"] == {"path": tmp_path / GEO, "updated": True, "verified": True}
    assert result["asn"]["verified"]
    assert (tmp_path / GEO).read_bytes() == GEO_DATA
    assert sorted(p.name for p in tmp_path.iterdir()) == [ASN, GEO]
    assert server.release.requests[0][2].startswith("openipdata-python/")


def test_digest_mismatch_leaves_no_file(server, tmp_path):
    server.release.geo_digest = "sha256:" + "0" * 64
    with pytest.raises(openipdata.OpenIPDataError, match="sha256 mismatch"):
        get(server, tmp_path, which=["geo"])
    assert list(tmp_path.iterdir()) == []


def test_unchanged_is_skipped(server, tmp_path):
    get(server, tmp_path)
    server.release.requests.clear()
    assert get(server, tmp_path)["geo"]["updated"] is False
    assert [r[0] for r in server.release.requests] == ["/api"]


def test_api_unreachable_warns_and_downloads_a_missing_file(server, tmp_path):
    server.release.api_status = 403
    with pytest.warns(openipdata.OpenIPDataWarning, match="sha256 check skipped.*403"):
        result = get(server, tmp_path, which=["asn"])
    assert result["asn"]["updated"] and not result["asn"]["verified"]
    assert (tmp_path / ASN).read_bytes() == ASN_DATA


def test_api_down_keeps_existing_file_and_force_replaces_it(server, tmp_path):
    (tmp_path / ASN).write_bytes(b"old")
    for status, body in [(403, None), (200, b"not json"), (200, b'{"assets":5}'), (200, b"null")]:
        server.release.api_status, server.release.api_body = status, body
        warned = []
        result = get(server, tmp_path, which=["asn"], on_warning=warned.append)
        assert result["asn"] == {"path": tmp_path / ASN, "updated": False, "verified": False}
        assert "sha256 check skipped, kept the existing file" in warned[0]
        assert (tmp_path / ASN).read_bytes() == b"old"
    forced = get(server, tmp_path, which=["asn"], force=True, on_warning=warned.append)
    assert forced["asn"] == {"path": tmp_path / ASN, "updated": True, "verified": False}
    assert (tmp_path / ASN).read_bytes() == ASN_DATA


def test_malformed_release_json_downloads_unverified(server, tmp_path):
    server.release.api_body = b"{"
    assert get(server, tmp_path, which=["asn"], on_warning=lambda m: None)["asn"]["verified"] is False


@pytest.mark.parametrize(
    "broken",
    [{"geo_digest": "sha256:" + "0" * 64}, {"truncate": True}, {"redirect": "https://127.0.0.1:1/"}],
)
def test_good_file_stays_after_a_failure(server, tmp_path, broken):
    (tmp_path / GEO).write_bytes(b"old")
    vars(server.release).update(broken)
    with pytest.raises(openipdata.OpenIPDataError):
        get(server, tmp_path, which=["geo"])
    assert (tmp_path / GEO).read_bytes() == b"old"
    assert [p.name for p in tmp_path.iterdir()] == [GEO]


def test_truncated_body_is_incomplete(server, tmp_path):
    server.release.truncate = True
    with pytest.raises(openipdata.OpenIPDataError, match="incomplete"):
        get(server, tmp_path, which=["geo"])
    assert list(tmp_path.iterdir()) == []


def test_bad_content_length(server, tmp_path):
    server.release.length = "abc"
    with pytest.raises(openipdata.OpenIPDataError, match="bad Content-Length"):
        get(server, tmp_path, which=["geo"])
    assert list(tmp_path.iterdir()) == []


def test_download_in_several_pieces(server, tmp_path):
    server.release.geo = b"\x07" * 700_000 + GEO_DATA
    server.release.geo_digest = sha(server.release.geo)
    server.release.pieces = 20
    assert get(server, tmp_path, which=["geo"])["geo"]["verified"]
    assert (tmp_path / GEO).read_bytes() == server.release.geo


def test_mismatch_and_404_are_retried_once(server, tmp_path):
    server.release.first_digest = "sha256:" + "0" * 64
    assert get(server, tmp_path, which=["geo"])["geo"]["verified"]
    assert [r[0] for r in server.release.requests] == ["/api", f"/dl/{GEO}", "/api", f"/dl/{GEO}"]
    server.release.first_digest = None
    server.release.miss_once = True
    server.release.requests.clear()
    assert get(server, tmp_path, which=["asn"])["asn"]["verified"]
    assert [r[0] for r in server.release.requests] == ["/api", f"/dl/{ASN}", "/api", f"/dl/{ASN}"]


def test_one_failed_file_does_not_stop_the_other(server, tmp_path):
    server.release.geo_digest = "sha256:" + "0" * 64
    with pytest.raises(openipdata.OpenIPDataError) as err:
        get(server, tmp_path)
    assert GEO in str(err.value) and ASN not in str(err.value)
    assert server.release.count(f"/dl/{GEO}") == 2
    assert err.value.result == {"asn": {"path": tmp_path / ASN, "updated": True, "verified": True}}
    assert [p.name for p in tmp_path.iterdir()] == [ASN]


def test_directory_in_place_of_the_file(server, tmp_path):
    (tmp_path / GEO).mkdir()
    with pytest.raises(openipdata.OpenIPDataError, match="not a file"):
        get(server, tmp_path)
    assert (tmp_path / ASN).read_bytes() == ASN_DATA
    with pytest.raises(openipdata.OpenIPDataError, match="cannot open"):
        openipdata.lookup("203.0.113.5", tmp_path)


def test_token_goes_to_the_api_url_only(server, tmp_path, monkeypatch):
    monkeypatch.setenv("GITHUB_TOKEN", "test-token")
    get(server, tmp_path)
    openipdata.api("8.8.8.8", base_url=server.origin)
    assert server.release.auth == ["Bearer test-token", None, None, None]


def test_rejected_token_is_dropped_with_a_warning(server, tmp_path, monkeypatch):
    monkeypatch.setenv("GITHUB_TOKEN", "stale-token")
    server.release.stale_token = True
    warned = []
    assert get(server, tmp_path, on_warning=warned.append)["asn"]["verified"]
    assert len(warned) == 1 and "rejected GITHUB_TOKEN" in warned[0] and "stale-token" not in warned[0]
    auth = [a for r, a in zip(server.release.requests, server.release.auth) if r[0] == "/api"]
    assert auth == ["Bearer stale-token", None]


def test_malformed_release_assets_are_skipped(server, tmp_path):
    assets = [None, 5, "x", [], {"name": 5, "digest": sha(ASN_DATA)}, {"name": ["a"], "digest": sha(ASN_DATA)},
              {"name": ASN, "digest": sha(ASN_DATA)}]
    server.release.api_body = json.dumps({"assets": assets}).encode()
    warned = []
    assert get(server, tmp_path, which=["asn"], on_warning=warned.append)["asn"]["verified"]
    assert warned == []


def test_warnings_point_at_the_caller(server, tmp_path, monkeypatch):
    monkeypatch.setenv("GITHUB_TOKEN", "stale-token")
    server.release.stale_token = True
    server.release.api_status = 403
    (tmp_path / GEO).write_bytes(b"old")
    with warnings.catch_warnings(record=True) as caught:
        warnings.simplefilter("always")
        get(server, tmp_path)
    # A rejected token, a kept file and an unchecked download.
    assert len(caught) == 3
    assert [w.filename for w in caught] == [__file__] * 3


def test_bad_token_is_never_quoted(server, tmp_path, monkeypatch):
    monkeypatch.setenv("GITHUB_TOKEN", "bad\ntoken")
    warned = []
    get(server, tmp_path, on_warning=warned.append)
    assert warned == [] and server.release.auth[0] is None


def test_network_failures_are_openipdata_errors(server, tmp_path):
    with pytest.raises(openipdata.OpenIPDataError) as err:
        openipdata.api("8.8.8.8", base_url="http://127.0.0.1:1")
    assert err.value.__cause__ is not None
    with pytest.raises(openipdata.OpenIPDataError):
        openipdata.download(tmp_path, ["asn"], base_url="http://127.0.0.1:1/", api_url=f"{server.origin}/api")


def test_redirected_post_is_refused(server):
    with pytest.raises(openipdata.OpenIPDataError, match="unexpected redirect"):
        openipdata.api_bulk(["8.8.8.8"], base_url=server.origin + "/moved")
    assert len(server.release.requests) == 1


def test_api_answer_over_64_mb_is_refused(server):
    with pytest.raises(openipdata.OpenIPDataError, match="larger than"):
        openipdata.api("8.8.8.8", base_url=server.origin + "/huge")


def test_unverified_non_mmdb_is_refused(server, tmp_path):
    server.release.api_status = 500
    server.release.geo = b"<html>sign in</html>"
    with pytest.raises(openipdata.OpenIPDataError, match="not an MMDB"):
        get(server, tmp_path, which=["geo"], on_warning=lambda m: None)
    assert list(tmp_path.iterdir()) == []


@pytest.mark.parametrize("chunked", [False, True])
def test_size_cap(server, tmp_path, chunked):
    server.release.chunked = chunked
    with pytest.raises(openipdata.OpenIPDataError, match="larger than 100 bytes"):
        get(server, tmp_path, max_bytes=100)
    assert list(tmp_path.iterdir()) == []


def test_redirect_to_plain_http_is_refused_to_this_machine_too(server, tmp_path):
    for location in ["http://example.com/", server.origin + "/dl/", "/dl/"]:
        server.release.redirect = location
        server.release.requests.clear()
        with pytest.raises(openipdata.OpenIPDataError, match="non-HTTPS"):
            get(server, tmp_path, which=["geo"])
        assert len(server.release.requests) == 2
        assert list(tmp_path.iterdir()) == []


def test_lookup(published):
    hit = openipdata.lookup("203.0.113.5", published)
    assert hit["city"]["names"]["en"] == "Lisbon"
    assert hit["country"]["iso_code"] == "PT"
    assert hit["asn"] == {"autonomous_system_number": 64500, "autonomous_system_organization": "Example Net"}
    spain = openipdata.lookup("198.51.100.1", published)
    assert spain["country"]["iso_code"] == "ES" and "asn" not in spain
    assert openipdata.lookup("192.0.2.1", published) is None


def test_lookup_with_one_file_and_after_download(server, tmp_path):
    with pytest.raises(openipdata.OpenIPDataError, match="no database files"):
        openipdata.lookup("203.0.113.5", tmp_path)
    get(server, tmp_path, which=["asn"])
    assert list(openipdata.lookup("203.0.113.5", tmp_path)) == ["asn"]
    get(server, tmp_path)
    assert openipdata.lookup("203.0.113.5", tmp_path)["city"]["names"]["en"] == "Lisbon"


def test_command_line_lookup(published):
    out = io.StringIO()
    with contextlib.redirect_stdout(out):
        assert main(["lookup", "203.0.113.5", "--dir", str(published)]) == 0
    assert json.loads(out.getvalue())["asn"]["autonomous_system_number"] == 64500


def test_api_and_bulk(server):
    base = server.origin
    assert openipdata.api("2001:db8::1", base_url=base) == {"ip": "2001:db8::1", "asn": 64500}
    assert openipdata.api_bulk(["192.0.2.1", "192.0.2.2"], base_url=base) == [{"ip": "192.0.2.1"}, {"ip": "192.0.2.2"}]
    assert server.release.requests[1][1] == b"192.0.2.1\n192.0.2.2"
    with pytest.raises(openipdata.OpenIPDataError, match="not a public address") as err:
        openipdata.api("10.0.0.1", base_url=base)
    assert err.value.status == 400


@pytest.mark.parametrize("bad", ["", "example.com", "1.2.3", "1.2.3.4/24", "../ip", "1.2.3.4?x=1", "fe80::1%eth0", 5])
def test_bad_ip(server, tmp_path, bad):
    with pytest.raises(openipdata.OpenIPDataError, match="not an IP address"):
        openipdata.api(bad, base_url=server.origin)
    with pytest.raises(openipdata.OpenIPDataError, match="not an IP address"):
        openipdata.api_bulk(["8.8.8.8", bad], base_url=server.origin)
    with pytest.raises(openipdata.OpenIPDataError, match="not an IP address"):
        openipdata.lookup(bad, tmp_path)
    assert server.release.requests == []


def test_bulk_over_1000(server):
    with pytest.raises(openipdata.OpenIPDataError, match="at most 1000"):
        openipdata.api_bulk(["8.8.8.8"] * 1001, base_url=server.origin)
    assert server.release.requests == []
    assert len(openipdata.api_bulk(["8.8.8.8"] * 1000, base_url=server.origin)) == 1000
