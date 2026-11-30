#!/usr/bin/env python3
"""Run the Windows-to-Windows acceptance case on a disposable hosted runner."""

import ctypes
from contextlib import contextmanager
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import sys
import tempfile
import time

HIDDEN = getattr(subprocess, "CREATE_NO_WINDOW", 0)


def free_port():
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        return listener.getsockname()[1]


@contextmanager
def daemon(command, port, log):
    with log.open("wb") as output:
        process = subprocess.Popen(command, stdout=output, stderr=subprocess.STDOUT, creationflags=HIDDEN)
        try:
            for _ in range(100):
                if process.poll() is not None:
                    break
                try:
                    socket.create_connection(("127.0.0.1", port), timeout=.1).close()
                except OSError:
                    time.sleep(.05)
                    continue
                break
            else:
                raise RuntimeError(f"{log.stem} did not start")
            if process.poll() is not None:
                raise RuntimeError(f"{log.stem} exited before accepting connections")
            yield
        finally:
            if process.poll() is None:
                subprocess.run(["taskkill.exe", "/PID", str(process.pid), "/T", "/F"],
                               stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, creationflags=HIDDEN)
            process.wait(timeout=10)


def write(path, text):
    path.write_text(text, encoding="utf-8", newline="\n")


def measure(root):
    stamp = 1700000000123456700
    probe = root / "mtime-probe"
    probe.touch(exist_ok=False)
    try:
        os.utime(probe, ns=(stamp, stamp))
        return abs(probe.stat().st_mtime_ns - stamp)
    finally:
        probe.unlink()


def main():
    if os.name != "nt" or os.environ.get("GITHUB_ACTIONS") != "true":
        raise SystemExit("Run this helper on a disposable GitHub-hosted Windows runner.")
    openssh = Path(os.environ["SystemRoot"]) / "System32" / "OpenSSH"
    os.environ["PATH"] = str(openssh) + os.pathsep + os.environ["PATH"]
    package = Path(sys.argv[1]).resolve(strict=True)
    runner_temp = Path(os.environ["RUNNER_TEMP"]).resolve(strict=True)
    filesystem = ctypes.create_unicode_buffer(16)
    if not ctypes.windll.kernel32.GetVolumeInformationW(runner_temp.anchor, None, 0, None, None, None, filesystem, len(filesystem)) or filesystem.value != "NTFS":
        raise SystemExit("The fixture requires local NTFS.")

    with tempfile.TemporaryDirectory(prefix="irisync-openssh-", dir=runner_temp) as work:
        root = Path(work)
        for side in ("local", "remote"):
            backup = root / side / ".sync-conflicts"
            backup.mkdir(parents=True)
            write(backup / "identity", "acceptance-backup")
        local, remote = root / "local", root / "remote"
        for name in ("controller-ledger", "agent-ledger"):
            (root / name).mkdir()
        for name in ("key-client", "key-host"):
            subprocess.run([openssh / "ssh-keygen.exe", "-q", "-t", "ed25519", "-N", "", "-f", root / name],
                           check=True, creationflags=HIDDEN)
        ssh_port, relay_port, http_port = (free_port() for _ in range(3))
        if len({ssh_port, relay_port, http_port}) != 3:
            raise RuntimeError("Fixture port selection collided")
        public_key = (root / "key-host.pub").read_text(encoding="utf-8").split()[:2]
        write(root / "known_hosts", f"irisync-acceptance {' '.join(public_key)}\n")
        policy = root / "agent.json"
        write(policy, json.dumps([{
            "pair": "acceptance", "root": remote.as_posix(), "ledger": str(root / "agent-ledger"),
            "directions": ["local-to-remote", "remote-to-local"], "backup": {"token": "acceptance-backup"},
        }]))
        server_config = root / "sshd_config"
        agent = package / "irisync-agent.exe"
        write(server_config, f"Port {ssh_port}\nListenAddress 127.0.0.1\nPasswordAuthentication no\n"
              f"KbdInteractiveAuthentication no\nStrictModes no\nHostKey \"{(root/'key-host').as_posix()}\"\n"
              f"AuthorizedKeysFile \"{(root/'key-client.pub').as_posix()}\"\n"
              f"PidFile \"{(root/'sshd.pid').as_posix()}\"\nDisableForwarding yes\nPermitTTY no\nLogLevel VERBOSE\n"
              f"SetEnv IRISYNC_AGENT_TRANSFER_CONFIG={policy.as_posix()}\nForceCommand {agent} --stdio\n")
        settings = root / "controller.yaml"
        write(settings, f"server: {{http: {{listen: '127.0.0.1:{http_port}'}}}}\n"
              "sync: {min_delay: 500ms, idle_delay: 200ms, max_delay: 800ms, retry_interval: 200ms}\n"
              "pairs:\n  - id: acceptance\n    startup: stop\n"
              f"    local: {{path: '{local.as_posix()}'}}\n"
              f"    remote: {{path: '{remote.as_posix()}', ssh: {{host: irisync-acceptance}}}}\n")

        # The hosted account is disposable. Preserve any configuration already present.
        client_config = Path.home() / ".ssh" / "config"
        client_config.parent.mkdir(exist_ok=True)
        prior = client_config.read_bytes() if client_config.exists() else None
        directive = (f"Host irisync-acceptance\n  HostName 127.0.0.1\n  Port {relay_port}\n"
                     f"  User {os.environ['USERNAME']}\n  IdentityFile \"{(root/'key-client').as_posix()}\"\n"
                     f"  IdentitiesOnly yes\n  HostKeyAlias irisync-acceptance\n"
                     f"  UserKnownHostsFile \"{(root/'known_hosts').as_posix()}\"\n  GlobalKnownHostsFile none\nHost *\n")
        client_config.write_bytes(directive.encode("utf-8") + (prior or b""))
        controller = package / "irisync-controller.exe"
        tolerance = max(measure(local), measure(remote)) + 100
        print(f"NTFS; measured mtime tolerance {tolerance} ns", flush=True)
        try:
            with daemon([openssh / "sshd.exe", "-D", "-e", "-f", server_config], ssh_port, root / "sshd.log"), daemon(
                [controller, "serve", "--config", settings, "--ledger", root / "controller-ledger",
                 "--backup-token", "acceptance-backup"], http_port, root / "controller.log"
            ):
                result = subprocess.run([
                    sys.executable, Path(__file__).with_name("acceptance-matrix.py"),
                    "--url", f"http://127.0.0.1:{http_port}",
                    "--local-root", local, "--remote-root", remote,
                    "--relay-port", str(relay_port), "--ssh-host", "127.0.0.1", "--ssh-port", str(ssh_port),
                    "--mtime-tolerance-ns", str(tolerance),
                ], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, encoding="utf-8", errors="replace",
                    timeout=180, creationflags=HIDDEN)
                for line in result.stdout.splitlines():
                    if line.startswith(("PASS ", "RuntimeError:")):
                        print(line, flush=True)
                result.check_returncode()
        except (RuntimeError, subprocess.CalledProcessError, subprocess.TimeoutExpired):
            for name in ("sshd.log", "controller.log"):
                log = root / name
                if log.exists():
                    lines = log.read_text(errors="replace").splitlines()
                    markers = ("listening", "Accepted publickey", "Permission denied", "Authentication",
                               "could not", "fatal", "failed", "Starting session")
                    for marker in markers:
                        if any(marker.lower() in line.lower() for line in lines):
                            print(f"{name}: {marker}", flush=True)
            raise
        finally:
            if prior is None:
                client_config.unlink(missing_ok=True)
            else:
                client_config.write_bytes(prior)


if __name__ == "__main__":
    main()
