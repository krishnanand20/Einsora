"""Fixtures: the real einsora binary, running `einsora dev` with local accounts, for the SDK to
drive; and a check that the SDK knows every field the server sends."""

from __future__ import annotations

import dataclasses
import os
import shutil
import socket
import subprocess
import tempfile
import time
from collections.abc import Iterator
from dataclasses import dataclass
from pathlib import Path
from typing import Any, TypeVar

import httpx
import pytest

from einsora import Einsora
from einsora._parse import json_name

T = TypeVar("T")
REPO = Path(__file__).resolve().parents[3]
PASSWORD = "correct horse battery staple"  # a test account's, on a throwaway database
CSRF = {"X-Einsora-CSRF": "1"}  # what the dashboard sends with a password


# What einsora says when its port is taken (cmd/einsora/up.go's listen), and what the OS says.
_PORT_TAKEN = ("something is already listening on", "address already in use")


def _free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


@pytest.fixture(scope="session")
def einsora_bin(tmp_path_factory: pytest.TempPathFactory) -> Path:
    """The einsora binary, built from this checkout, so the tests talk to the server as it is."""
    if os.environ.get("EINSORA_SDK_NO_SERVER") == "1":
        pytest.skip("EINSORA_SDK_NO_SERVER=1: the tests against a real server are off")
    go = shutil.which("go")
    if go is None:
        pytest.fail(
            "these tests build the einsora server, which needs Go (https://go.dev/dl); set "
            "EINSORA_SDK_NO_SERVER=1 to run only the others"
        )
    out = tmp_path_factory.mktemp("bin") / "einsora"
    subprocess.run(
        [go, "build", "-o", str(out), "./cmd/einsora"], cwd=REPO / "controlplane", check=True
    )
    return out


@dataclass
class Server:
    url: str
    log: Path

    def sign_in(self, email: str, password: str = PASSWORD) -> Einsora:
        """A client with a new API token for an account, made as the dashboard makes one."""
        with httpx.Client(base_url=self.url, headers=CSRF, trust_env=False) as browser:
            browser.post(
                "/v1/auth/login", json={"email": email, "password": password}
            ).raise_for_status()
            return self._token(browser, password)

    def accept(self, token: str, password: str = PASSWORD) -> Einsora:
        """Accepts an invite with its link's token, and returns a client for the new account."""
        with httpx.Client(base_url=self.url, headers=CSRF, trust_env=False) as browser:
            browser.post(
                "/v1/invites/accept", json={"token": token, "password": password}
            ).raise_for_status()
            return self._token(browser, password)

    def _token(self, browser: httpx.Client, password: str) -> Einsora:
        resp = browser.post(
            "/v1/tokens", json={"name": "sdk-test", "expires_in_days": 1, "password": password}
        )
        resp.raise_for_status()
        return Einsora(self.url, token=resp.json()["token"], environ={})


@pytest.fixture(scope="session")
def server(einsora_bin: Path) -> Iterator[Server]:
    """`einsora dev` (the fake runtime, which runs workloads at once) with local accounts, on a
    new SQLite database. The owner is owner@example.com; the dev seed adds teams acme and globex."""
    with tempfile.TemporaryDirectory(prefix="einsora-sdk-") as tmp:
        os.chmod(tmp, 0o700)
        # Only these settings: never one from the environment that could name a real database.
        env = {
            "PATH": os.environ.get("PATH", ""),
            "HOME": tmp,
            "EINSORA_ENV": "dev",
            "EINSORA_AUTH_MODE": "local",
            "EINSORA_DATABASE_URL": f"sqlite:{tmp}/einsora.db",
            "EINSORA_CONTROLLER_INTERVAL": "100ms",
            "EINSORA_FAKE_CAPACITY": "l40s-48gb=8,a100-80gb=2,cpu-4c-16g=4",
            "EINSORA_LOG_LEVEL": "warn",
        }
        subprocess.run(
            [str(einsora_bin), "setup", "-email", "owner@example.com", "-password-stdin"],
            input=PASSWORD + "\n",
            text=True,
            env=env,
            check=True,
            capture_output=True,
        )
        log = Path(tmp) / "server.log"
        for attempt in range(1, 4):
            port = _free_port()
            env["EINSORA_HTTP_ADDR"] = f"127.0.0.1:{port}"
            env["EINSORA_ACCESS_ADDR"] = f"127.0.0.1:{_free_port()}"
            url = f"http://127.0.0.1:{port}"
            with log.open("w") as out:
                proc = subprocess.Popen(
                    [str(einsora_bin), "dev"], env=env, stdout=out, stderr=subprocess.STDOUT
                )
            started = False
            try:
                started = _ready(proc, url)
                if started:
                    break
                # Another program can take a port between our choosing it and the server binding
                # it: choose others and try again.
                said = log.read_text()
                if proc.poll() is None or not any(m in said for m in _PORT_TAKEN):
                    raise RuntimeError(f"einsora dev didn't start:\n{said}")
                if attempt == 3:
                    raise RuntimeError(f"einsora dev found no free port:\n{said}")
            finally:
                if not started:
                    _stop(proc)
        try:
            yield Server(url, log)
        finally:
            _stop(proc)


def _ready(proc: subprocess.Popen[bytes], url: str, wait: float = 30) -> bool:
    """Whether the server answers /readyz within wait seconds; False once it has exited."""
    deadline = time.monotonic() + wait
    while True:
        try:
            if httpx.get(url + "/readyz", trust_env=False).status_code == 200:
                return True
        except httpx.TransportError:
            pass
        if proc.poll() is not None or time.monotonic() > deadline:
            return False
        time.sleep(0.1)


def _stop(proc: subprocess.Popen[bytes]) -> None:
    """Stops the server, killing it if it doesn't stop within 10 seconds."""
    proc.terminate()
    try:
        proc.wait(timeout=10)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait()


@pytest.fixture(scope="session")
def owner(server: Server) -> Iterator[Einsora]:
    client = server.sign_in("owner@example.com")
    yield client
    client.close()


def unknown_fields(obj: object, where: str = "") -> list[str]:
    """Every field the server sent that obj's type (or a type inside it) doesn't have: the SDK
    would keep it in ``raw``, but a user couldn't read it as an attribute."""
    if isinstance(obj, tuple):
        return [m for i, x in enumerate(obj) for m in unknown_fields(x, f"{where}[{i}]")]
    if not dataclasses.is_dataclass(obj) or isinstance(obj, type):
        return []
    where = where or type(obj).__name__
    fields = {json_name(f): f.name for f in dataclasses.fields(obj) if f.name != "raw"}
    raw: dict[str, Any] = getattr(obj, "raw", {})
    missing = [f"{where}.{k}" for k in raw if k not in fields]
    for key, name in fields.items():
        missing += unknown_fields(getattr(obj, name), f"{where}.{key}")
    return missing


def known(obj: T) -> T:
    """obj, after checking the SDK knows every field in it."""
    assert unknown_fields(obj) == [], "the server sends fields the SDK doesn't know"
    return obj
