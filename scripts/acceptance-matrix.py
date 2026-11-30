#!/usr/bin/env python3
"""Exercise a dedicated Irisync pair through a loopback relay and real OpenSSH."""

import argparse
from contextlib import contextmanager
import hashlib
import http.client
import json
import os
from pathlib import Path
import selectors
import socket
import socketserver
import subprocess
import threading
import time
from urllib.parse import urlsplit


class Relay(socketserver.ThreadingTCPServer):
    daemon_threads = True

    def __init__(self, port, upstream):
        super().__init__(("127.0.0.1", port), RelaySession)
        self.upstream = upstream
        self.active = set()
        self.lock = threading.Lock()
        self.paused = False

    def pause(self, enabled):
        with self.lock:
            self.paused = enabled
            if enabled:
                for connection in self.active:
                    try:
                        connection.shutdown(socket.SHUT_RDWR)
                    except OSError:
                        pass


class RelaySession(socketserver.BaseRequestHandler):
    def handle(self):
        server = self.server
        with server.lock:
            if server.paused:
                return
            server.active.add(self.request)
        try:
            with socket.create_connection(server.upstream, timeout=5) as peer, selectors.DefaultSelector() as selector:
                self.request.settimeout(5)
                selector.register(self.request, selectors.EVENT_READ, peer)
                selector.register(peer, selectors.EVENT_READ, self.request)
                while True:
                    for entry, _ in selector.select():
                        data = entry.fileobj.recv(65536)
                        if not data:
                            return
                        entry.data.sendall(data)
        except OSError:
            return
        finally:
            with server.lock:
                server.active.discard(self.request)


class Controller:
    def __init__(self, url, windows_http):
        self.port = url.port
        self.windows_http = windows_http

    def request(self, path, method="GET", payload=None, expected=200):
        body = json.dumps(payload) if payload is not None else None
        if self.windows_http:
            command = ["curl.exe", "--silent", "--show-error", "--max-time", "5", "--noproxy", "*",
                       "--request", method, "--write-out", "\n%{http_code}"]
            if body is not None:
                command += ["--header", "Content-Type: application/json", "--data-binary", "@-"]
            response = subprocess.run(command + [f"http://127.0.0.1:{self.port}{path}"], input=body,
                                      capture_output=True, encoding="utf-8", timeout=7, check=True).stdout
            text, status = response.rsplit("\n", 1)
            status = int(status)
        else:
            connection = http.client.HTTPConnection("127.0.0.1", self.port, timeout=5)
            try:
                headers = {"Content-Type": "application/json"} if body is not None else {}
                connection.request(method, path, body, headers)
                response = connection.getresponse()
                status, text = response.status, response.read()
            finally:
                connection.close()
        if status != expected:
            raise RuntimeError(f"Expected HTTP {expected}, got {status}")
        return json.loads(text)

    def operation(self, path, payload=None):
        op = self.request(f"/api/v1/pairs/acceptance/{path}", "POST", payload, 202)
        location = "/api/v1/operations/" + op["id"]
        def complete():
            state = self.request(location)["state"]
            if state == "failed":
                raise RuntimeError(f"Operation {path} failed")
            return state == "succeeded"
        until(complete, f"operation {path}")

    def pair(self):
        return self.request("/api/v1/pairs/acceptance")

    def records(self, path):
        return self.request("/api/v1/" + path)


def until(predicate, label, seconds=60):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        if predicate():
            return
        time.sleep(0.15)
    raise RuntimeError(f"Timed out waiting for {label}")


@contextmanager
def writer(root, uses_flock):
    if uses_flock:
        import fcntl
        with (root / ".sync-conflicts" / "writer.lock").open("rb") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            yield
    else:
        yield


def write(root, use_flock, name, content):
    path = root / name
    with writer(root, use_flock):
        path.write_bytes(content)
        timestamp = (time.time_ns() // 1_000_000_000) * 1_000_000_000 + 123_456_700
        os.utime(path, ns=(timestamp, timestamp))
    return path.stat().st_mtime_ns


def sha(path):
    try:
        return hashlib.sha256(path.read_bytes()).hexdigest()
    except (FileNotFoundError, PermissionError):
        return None


def audit(controller, name):
    for event in controller.records("pairs/acceptance/conflicts")["items"]:
        if event["path"] == name and event["outcome"] == "confirmed":
            return event
    return None


def exercise(args, controller, relay):
    left, right = args.local_root, args.remote_root
    left_lock, right_lock = args.local_flock, args.remote_flock
    if controller.pair()["actual_state"] != "stopped":
        raise RuntimeError("Acceptance pair must start stopped")
    expected_setup = {".sync-conflicts"}
    for root in (left, right):
        if {entry.name for entry in root.iterdir()} != expected_setup:
            raise RuntimeError("Use fresh dedicated roots with only a prepared .sync-conflicts directory")

    def copied(dest, name, payload, mtime):
        digest = hashlib.sha256(payload).hexdigest()
        until(lambda: sha(dest / name) == digest, f"content of {name}")
        actual = (dest / name).stat().st_mtime_ns
        if abs(actual - mtime) > args.mtime_tolerance_ns:
            raise RuntimeError(f"Unexpected mtime delta: {abs(actual - mtime)} ns")

    local = b"contents from controller\n"
    remote = b"contents from agent\n"
    local_time = write(left, left_lock, "from-controller.txt", local)
    remote_time = write(right, right_lock, "from-agent.txt", remote)
    controller.operation("start")
    copied(right, "from-controller.txt", local, local_time)
    copied(left, "from-agent.txt", remote, remote_time)
    until(lambda: controller.pair()["phase"] == "watching", "initial synchronization")
    print("PASS initial copy, SHA-256 and mtime in both directions", flush=True)

    for source, source_lock, dest, name in [
        (left, left_lock, right, "from-controller.txt"),
        (right, right_lock, left, "from-agent.txt"),
    ]:
        payload = b"new version\n"
        modified = write(source, source_lock, name, payload)
        copied(dest, name, payload, modified)
        def baseline():
            return any(row["path"] == name and row["baseline"]
                       and row["baseline"]["sha256"] == hashlib.sha256(payload).hexdigest()
                       for row in controller.records("pairs/acceptance/files")["items"])
        until(baseline, "confirmed replacement")
        with writer(source, source_lock):
            (source / name).unlink()
        until(lambda: not (dest / name).exists(), f"deletion of {name}")
        until(lambda: any(item.read_bytes() == payload for item in (dest / ".sync-conflicts").glob("*.backup")),
              "backup of deleted content")
    print("PASS replacement and deletion with retained backups in both directions", flush=True)

    for name in ("conflict.txt", "delete-conflict.txt"):
        modified = write(left, left_lock, name, b"base\n")
        copied(right, name, b"base\n", modified)

    controller.operation("stop")
    until(lambda: controller.pair()["actual_state"] == "stopped", "graceful stop")
    winner = b"controller wins\n"
    loser = b"agent loses\n"
    modified = write(left, left_lock, "conflict.txt", winner)
    write(right, right_lock, "conflict.txt", loser)
    modified_delete = write(left, left_lock, "delete-conflict.txt", winner)
    with writer(right, right_lock):
        (right / "delete-conflict.txt").unlink()
    controller.operation("start")
    copied(right, "conflict.txt", winner, modified)
    copied(right, "delete-conflict.txt", winner, modified_delete)
    for name in ("conflict.txt", "delete-conflict.txt"):
        until(lambda: audit(controller, name), "conflict audit")
    until(lambda: any(item.read_bytes() == loser for item in (right / ".sync-conflicts").glob("*.backup")),
          "losing version backup")
    print("PASS graceful stop, both conflict types, audit and backup", flush=True)

    relay.pause(True)
    try:
        until(lambda: controller.pair()["connection_state"] == "reconnecting", "real OpenSSH disconnect")
        local_time = write(left, left_lock, "during-disconnect-local.txt", local)
        remote_time = write(right, right_lock, "during-disconnect-remote.txt", remote)
    finally:
        relay.pause(False)
    copied(right, "during-disconnect-local.txt", local, local_time)
    copied(left, "during-disconnect-remote.txt", remote, remote_time)
    until(lambda: controller.pair()["phase"] == "watching", "recovered watch")
    controller.operation("stop", {"immediate": True})
    until(lambda: controller.pair()["actual_state"] == "stopped", "immediate stop")
    print("PASS real OpenSSH reconnect, recovery scans and immediate stop", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", required=True)
    parser.add_argument("--local-root", type=Path, required=True)
    parser.add_argument("--remote-root", type=Path, required=True)
    parser.add_argument("--local-flock", action="store_true")
    parser.add_argument("--remote-flock", action="store_true")
    parser.add_argument("--windows-http", action="store_true", help="Use Windows curl from WSL for the loopback API")
    parser.add_argument("--relay-port", type=int, required=True)
    parser.add_argument("--ssh-host", required=True)
    parser.add_argument("--ssh-port", type=int, required=True)
    parser.add_argument("--mtime-tolerance-ns", type=int, required=True)
    args = parser.parse_args()
    url = urlsplit(args.url)
    if url.scheme != "http" or url.hostname != "127.0.0.1" or not url.port or (url.path not in ("", "/")) or url.query or url.fragment or url.username is not None:
        parser.error("Use a dedicated HTTP Controller on 127.0.0.1 with an explicit port")
    if not 0 <= args.mtime_tolerance_ns <= 1_000_000_000:
        parser.error("The measured mtime tolerance must be between 0 and 1 second")
    if args.local_root.resolve() == args.remote_root.resolve():
        parser.error("Use separate local and remote roots")
    controller = Controller(url, args.windows_http)
    with Relay(args.relay_port, (args.ssh_host, args.ssh_port)) as relay:
        thread = threading.Thread(target=relay.serve_forever, daemon=True)
        thread.start()
        try:
            exercise(args, controller, relay)
        finally:
            relay.pause(True)
            relay.shutdown()
            thread.join()


if __name__ == "__main__":
    main()
