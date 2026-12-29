"""Rehearse an upgrade and cold restore with synthetic data in a private directory."""

from contextlib import closing, contextmanager
import hashlib
from http.server import BaseHTTPRequestHandler
import json
from pathlib import Path
import secrets
import socket
import socketserver
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
from urllib.request import build_opener, ProxyHandler, Request


class EmptyDocker(BaseHTTPRequestHandler):
    # The v0.6 server requires a Docker ping before serving requests.
    def do_GET(self):
        if self.path == "/_ping":
            data = b"OK"
        elif self.path.split("?")[0].endswith("/containers/json"):
            data = b"[]"
        else:
            self.send_error(404)
            return
        self.send_response(200)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *args):
        pass


def require(value, label):
    if not value:
        raise RuntimeError(label)


@contextmanager
def server(binary, path, password):
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        addr = "127.0.0.1:%d" % sock.getsockname()[1]
    env = dict(HOME=str(path.parent), LISTEN=addr, AUTH_USER="admin", AUTH_PASS=password,
               DB_PATH=str(path), DOCKER_HOST=f"unix://{path.parent}/empty.sock")
    http = build_opener(ProxyHandler({}))
    base = "http://" + addr
    token = ""

    def api(route, payload=None):
        data = json.dumps(payload).encode() if payload is not None else None
        headers = {"Content-Type": "application/json"}
        if token:
            headers["Authorization"] = "Bearer " + token
        with http.open(Request(base + "/api/" + route, data, headers), timeout=10) as r:
            return json.load(r)

    with subprocess.Popen([binary], cwd=path.parent, env=env) as proc:
        try:
            deadline = time.monotonic() + 30
            while True:
                require(proc.poll() is None, "server exited during upgrade rehearsal")
                try:
                    with http.open(base + "/healthz", timeout=2) as r:
                        require(r.status == 200, "health check failed")
                    break
                except OSError:
                    if time.monotonic() >= deadline:
                        raise
                    time.sleep(0.1)
            token = api("login", {"username": "admin", "password": password})["token"]
            require(token, "missing dashboard session")
            yield api
        finally:
            proc.terminate()
            try:
                proc.wait(timeout=15)
            except subprocess.TimeoutExpired:
                proc.kill()
                raise
            require(proc.returncode == 0, "unclean server shutdown")


def backup(source, destination):
    require(source.is_file() and not destination.exists(), "expected new backup path")
    with closing(sqlite3.connect(source)) as src, closing(sqlite3.connect(destination)) as dst:
        src.backup(dst)
        require(dst.execute("PRAGMA integrity_check").fetchone() == ("ok",), "backup corrupt")


def verify_database(path, upgraded):
    with closing(sqlite3.connect(path)) as db:
        require(db.execute("PRAGMA integrity_check").fetchone() == ("ok",), "integrity")
        require(db.execute("PRAGMA foreign_key_check").fetchall() == [], "foreign keys")
        version = db.execute("PRAGMA user_version").fetchone()[0]
        require(version > 6 if upgraded else version == 6, f"unexpected schema {version}")
        for table, count in (("logs", 600), ("metrics", 240), ("access", 900),
                             ("snapshots", 1), ("deploys", 2 if upgraded else 1)):
            require(db.execute(f"SELECT COUNT(*) FROM {table}").fetchone() == (count,), table)
        tables = {row[0] for row in db.execute("SELECT name FROM sqlite_master WHERE type='table'")}
        for name in ("otlp_metrics", "container_events", "users"):
            require((name in tables) == upgraded, name)
        columns = {row[1] for row in db.execute("PRAGMA table_info(alerts)")}
        require(("delivery" in columns) == upgraded, "alerts.delivery")
        db.execute("INSERT INTO logs_fts(logs_fts,rank) VALUES('integrity-check',1)")
        db.rollback()
        return version


def verify_api(api, upgraded):
    require(len(api("logs?app=shop&limit=500")["logs"]) == 300, "shop logs")
    require(len(api("logs?app=blog&q=payments")["logs"]) == 8, "historic search")
    require(any(a["message"] == "historic" for a in api("alerts?app=shop")["alerts"]), "alerts")
    require(len(api("snapshots?app=shop")["snapshots"]) == 1, "duplicate snapshot")
    if upgraded:
        report = api("snapshots/1/recorder")
        require(report["events"] == [] and report["explanation"]["code"] == "oom", "legacy evidence")
        snapshot = report["snapshot"]
    else:
        snapshot = api("snapshots/1")
    require(snapshot["exit_code"] == 137 and snapshot["oom_killed"], "legacy OOM")
    require(len(snapshot["metrics"]) == 30 and len(snapshot["logs"]) == 2, "snapshot history")
    require(snapshot["deploy"]["version"] == "before", "prior deploy")


def rehearse(root, seed, old, candidate):
    live, original, restored = (root / name for name in ("live.db", "backup.db", "restored.db"))
    password = secrets.token_hex(24)
    subprocess.run([seed, live], check=True, cwd=root)
    with closing(sqlite3.connect(live)) as db:
        db.executescript("""
            INSERT INTO alerts(ts,rule,app,kind,message) SELECT ts,'loop',app,'restart','historic' FROM snapshots;
            INSERT INTO deploys(ts,app,version,note) SELECT ts-1000,app,'before','' FROM snapshots;
        """)
    with server(old, live, password) as api:
        verify_api(api, False)
    verify_database(live, False)
    backup(live, original)
    digest = hashlib.sha256(original.read_bytes()).digest()
    print("Verified v0.6 schema 6 and created an offline SQLite backup", flush=True)

    with server(candidate, live, password) as api:
        verify_api(api, True)
        api("deploys", {"app": "shop", "version": "after"})
    version = verify_database(live, True)
    with server(candidate, live, password) as api:
        verify_api(api, True)
        require([d["version"] for d in api("deploys?app=shop")["deploys"]] == ["after", "before"],
                "new write missing after restart")
    require(verify_database(live, True) == version, "migration repeated")
    print(f"Verified schema 6 to {version}, FTS, 600 logs, 240 samples, 900 access rows, alerts, crash replay and restart", flush=True)

    # Always restore to a new destination. Never run old code on the migrated database.
    backup(original, restored)
    with server(old, restored, password) as api:
        verify_api(api, False)
    verify_database(restored, False)
    require(hashlib.sha256(original.read_bytes()).digest() == digest, "backup changed")
    print("Verified restored backup with the v0.6 server", flush=True)


if __name__ == "__main__":
    if len(sys.argv) != 4:
        raise SystemExit("usage: upgrade.py V06_SEED V06_SERVER CANDIDATE")
    with tempfile.TemporaryDirectory() as tmp:
        with socketserver.UnixStreamServer(tmp + "/empty.sock", EmptyDocker) as daemon:
            thread = threading.Thread(target=daemon.serve_forever, daemon=True)
            thread.start()
            try:
                rehearse(Path(tmp), *(Path(arg).resolve() for arg in sys.argv[1:]))
            finally:
                daemon.shutdown()
                thread.join()
