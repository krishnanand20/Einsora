"""The Einsora client: configuration, and sending requests safely (ADR-0037, ADR-0042)."""

from __future__ import annotations

import ipaddress
import json
import os
import random
import time
import uuid
from collections.abc import Callable, Mapping
from types import TracebackType
from typing import Any
from urllib.parse import urlsplit

import httpx

from . import _resources
from ._errors import APIConnectionError, APIError, EinsoraError, api_error
from ._parse import ResponseError, parse
from ._version import __version__
from .types import Catalog, Me

DEFAULT_URL = "http://127.0.0.1:8080"
DEFAULT_ATTEMPTS = 4
FIRST_BACKOFF = 0.5  # seconds; doubles each attempt
MAX_BACKOFF = 8.0
# The longest Retry-After the client waits out by itself; past it, the error says how long the
# server asked for, and the caller decides.
MAX_RETRY_AFTER = 10.0
# The most of a response the client reads: an export is bounded separately (MAX_EXPORT_BYTES).
MAX_RESPONSE_BYTES = 16 << 20
MAX_EXPORT_BYTES = 256 << 20
# The deepest JSON Go's encoding/json reads, which the client holds to on every Python: before
# 3.14, Python's own recursion limit refuses it sooner, at about 1,000.
MAX_JSON_DEPTH = 10_000

# Methods that are safe to send again; a POST or PATCH is only with an Idempotency-Key.
_IDEMPOTENT = frozenset({"GET", "HEAD", "PUT", "DELETE", "OPTIONS"})
# Answers that may pass if the request is sent again.
_TRANSIENT = frozenset({429, 502, 503, 504})


def _truthy(value: str) -> bool:
    return value.strip().lower() in {"1", "t", "true", "y", "yes", "on"}


def _loopback(host: str | None) -> bool:
    """Whether host is this machine: localhost, or a loopback address."""
    if host == "localhost":
        return True
    try:
        return ipaddress.ip_address(host or "").is_loopback
    except ValueError:
        return False


def token_safe(url: str, insecure_http: bool) -> bool:
    """Whether a token may be sent to url: over HTTPS, to this machine, or when the caller has
    accepted plain HTTP."""
    parts = urlsplit(url)
    return parts.scheme == "https" or insecure_http or _loopback(parts.hostname)


def _no_constant(name: str) -> Any:
    raise ValueError(f"{name} isn't JSON")


def loads(data: bytes) -> Any:
    """data as JSON exactly as Go reads it: UTF-8 without a byte-order mark, no NaN or Infinity,
    and nested at most MAX_JSON_DEPTH deep. Anything else is a ResponseError."""
    try:
        value = json.loads(data.decode("utf-8"), parse_constant=_no_constant)
    except (ValueError, RecursionError):
        raise ResponseError("the server's answer isn't JSON") from None
    if not _shallow(value):
        raise ResponseError(f"the server's answer is nested deeper than {MAX_JSON_DEPTH}")
    return value


def _shallow(value: Any) -> bool:
    """Whether no list or object in value is nested deeper than MAX_JSON_DEPTH: a level at a
    time, which is quick even for a large export."""
    level: list[Any] = [value] if type(value) in (dict, list) else []
    for _ in range(MAX_JSON_DEPTH):
        if not level:
            return True
        below: list[Any] = []
        for v in level:
            below += [c for c in (v.values() if type(v) is dict else v) if type(c) in (dict, list)]
        level = below
    return not level


class Einsora:
    """A client for an Einsora server's API.

    Arguments left out come from the environment, as for the ``einsora`` CLI: ``EINSORA_API_URL``
    (default ``http://127.0.0.1:8080``), ``EINSORA_TOKEN`` (an API token from the dashboard),
    ``EINSORA_TEAM`` (the team to act in; only the instance's owner may name another than their
    own), and ``EINSORA_INSECURE_HTTP``.

    The token is never sent over plain HTTP to another machine unless ``insecure_http`` is set,
    since anyone on the way could read it. A request that's safe to send again (a read, or a change
    sent with an ``Idempotency-Key``) is sent again, after growing, randomized waits, when the
    server is busy or unavailable or the connection is lost; nothing is ever done twice.

    Use it as a context manager, or call ``close()``, to close its connections.
    """

    def __init__(
        self,
        base_url: str | None = None,
        *,
        token: str | None = None,
        team: str | None = None,
        insecure_http: bool | None = None,
        timeout: float = 60.0,
        max_attempts: int = DEFAULT_ATTEMPTS,
        http_client: httpx.Client | None = None,
        dev_tenant: str | None = None,
        environ: Mapping[str, str] | None = None,
    ) -> None:
        env = os.environ if environ is None else environ
        url = base_url or env.get("EINSORA_API_URL") or DEFAULT_URL
        parts = urlsplit(url)
        if parts.username is not None or parts.password is not None:
            # It would be sent as Basic auth, and shown wherever the URL is.
            raise EinsoraError("the API's URL can't hold a user or password: pass token= instead")
        if parts.scheme not in {"http", "https"} or not parts.hostname:
            raise EinsoraError("the API's URL must be http:// or https:// with a host")
        self.base_url = url.rstrip("/")
        self._token = env.get("EINSORA_TOKEN", "") if token is None else token
        self.team = env.get("EINSORA_TEAM", "") if team is None else team
        # X-Dev-Tenant: for servers in development mode (einsora dev) only.
        self.dev_tenant = env.get("EINSORA_DEV_TENANT", "") if dev_tenant is None else dev_tenant
        insecure = (
            _truthy(env.get("EINSORA_INSECURE_HTTP", ""))
            if insecure_http is None
            else insecure_http
        )
        if self._token and not token_safe(self.base_url, insecure):
            raise EinsoraError(
                f"refusing to send the token over plain HTTP to {parts.netloc}: use https://, or "
                "set insecure_http=True (EINSORA_INSECURE_HTTP=true) if you trust every network "
                "in between"
            )
        if max_attempts < 1:
            raise ValueError("max_attempts must be 1 or more")
        self.max_attempts = max_attempts
        self._own_http = http_client is None
        # httpx would send even 127.0.0.1 through HTTP_PROXY, carrying the token in plain HTTP to
        # the proxy; Go's client, and so the CLI, never proxies this machine.
        local = parts.scheme == "http" and _loopback(parts.hostname)
        self._http = http_client or httpx.Client(
            timeout=timeout, follow_redirects=False, trust_env=not local
        )
        # Every attempt, its answer read too, ends within timeout seconds, as with Go's
        # http.Client.Timeout; httpx's own timeout is per read.
        self._timeout = timeout
        # Replaced in tests.
        self._sleep: Callable[[float], None] = time.sleep
        self._clock: Callable[[], float] = time.monotonic

        self.workloads = _resources.Workloads(self)
        self.machines = _resources.Machines(self)
        self.keys = _resources.Keys(self)
        self.teams = _resources.Teams(self)
        self.members = _resources.Members(self)
        self.invites = _resources.Invites(self)
        self.quotas = _resources.Quotas(self)
        self.usage = _resources.Usage(self)
        self.activity = _resources.Activity(self)

    def __repr__(self) -> str:
        team = f", team={self.team!r}" if self.team else ""
        return f"Einsora({self.base_url!r}{team})"  # never the token

    def close(self) -> None:
        """Closes the client's connections (not those of an ``http_client`` it was given)."""
        if self._own_http:
            self._http.close()

    def __enter__(self) -> Einsora:
        return self

    def __exit__(
        self,
        exc_type: type[BaseException] | None,
        exc: BaseException | None,
        tb: TracebackType | None,
    ) -> None:
        self.close()

    # The API itself.

    def me(self) -> Me:
        """Who the client acts as, in which team, and with which role."""
        return parse(Me, self._json("GET", "/v1/auth/me"))

    def catalog(self) -> Catalog:
        """What the caller can launch: regions (the first is the default), classes, and images."""
        return parse(Catalog, self._json("GET", "/v1/catalog"))

    def invite_link(self, token: str) -> str:
        """The dashboard's page for accepting an invite. The token goes in the fragment, which
        browsers never send to a server."""
        return f"{self.base_url}/invite#{token}"

    # Sending requests.

    def _json(
        self,
        method: str,
        path: str,
        *,
        params: Mapping[str, str] | None = None,
        body: object = None,
        idempotent: bool = False,
    ) -> Any:
        """Sends a request and returns its JSON answer (None for an empty one)."""
        resp, deadline = self._send(method, path, params=params, body=body, idempotent=idempotent)
        data = self._read(resp, MAX_RESPONSE_BYTES, deadline)
        return loads(data) if data else None

    def _read(self, resp: httpx.Response, limit: int, deadline: float) -> bytes:
        """Reads resp's body, refusing more than limit bytes or reading past deadline (from
        time.monotonic), and closes it."""
        chunks: list[bytes] = []
        size = 0
        try:
            for chunk in resp.iter_bytes():
                size += len(chunk)
                if size > limit:
                    raise ResponseError(f"the server's answer is larger than {limit >> 20} MiB")
                if time.monotonic() > deadline:
                    raise APIConnectionError(
                        f"the answer from {self.base_url} took longer than {self._timeout:g}s"
                    )
                chunks.append(chunk)
        except httpx.TransportError as e:
            raise APIConnectionError(f"reading from {self.base_url}: {e}") from e
        finally:
            resp.close()
        return b"".join(chunks)

    def _send(
        self,
        method: str,
        path: str,
        *,
        params: Mapping[str, str] | None = None,
        body: object = None,
        idempotent: bool = False,
    ) -> tuple[httpx.Response, float]:
        """Sends a request and returns a successful answer, unread, with the time.monotonic()
        by which it must be read, or raises the API's error.

        A request that's safe to send again (one of _IDEMPOTENT's methods, or idempotent, which
        sends one Idempotency-Key with every attempt) is sent again when the server is busy or
        unavailable or the connection is lost, up to max_attempts times, waiting a random time up to
        a doubling bound (full jitter), and never sooner than the server's Retry-After.
        """
        content = None if body is None else json.dumps(body).encode()
        headers = {"Accept": "application/json", "User-Agent": f"einsora-python/{__version__}"}
        if content is not None:
            headers["Content-Type"] = "application/json"
        if idempotent:
            headers["Idempotency-Key"] = str(uuid.uuid4())
        if self._token:
            headers["Authorization"] = f"Bearer {self._token}"
        if self.dev_tenant:
            headers["X-Dev-Tenant"] = self.dev_tenant
        if self.team:
            headers["X-Einsora-Team"] = self.team
        again = idempotent or method in _IDEMPOTENT
        attempt = 0
        while True:
            attempt += 1
            request = self._http.build_request(
                method, self.base_url + path, params=params, content=content, headers=headers
            )
            error: EinsoraError
            retry_after: float | None = None
            deadline = time.monotonic() + self._timeout
            try:
                resp = self._http.send(request, stream=True, follow_redirects=False)
            except httpx.TransportError as e:
                # Refused, lost, or timed out: worth another try, if it's safe.
                error, transient = APIConnectionError(f"reach {self.base_url}: {e}"), True
            else:
                if 200 <= resp.status_code < 300:
                    return resp, deadline
                api = self._error(resp, deadline)
                error, retry_after = api, api.retry_after
                transient = resp.status_code in _TRANSIENT or (
                    # The first request with this key is still running: its answer is moments away.
                    resp.status_code == 409 and api.code == "idempotency_key_in_use"
                )
            if (
                not again
                or not transient
                or attempt >= self.max_attempts
                or (retry_after or 0) > MAX_RETRY_AFTER
            ):
                raise error
            bound = min(MAX_BACKOFF, FIRST_BACKOFF * 2 ** (attempt - 1))
            # Full jitter, so many clients that failed together don't come back together.
            self._sleep(max(random.uniform(0, bound), retry_after or 0))  # noqa: S311 (no secrecy needed)

    def _error(self, resp: httpx.Response, deadline: float) -> APIError:
        """resp's error, as the API sent it: {"error": {"code", "message", "request_id"}}."""
        code = message = request_id = ""
        try:
            detail = loads(self._read(resp, 1 << 20, deadline)).get("error", {})
            if isinstance(detail, dict):
                code = str(detail.get("code") or "")
                message = str(detail.get("message") or "")
                request_id = str(detail.get("request_id") or "")
        except (EinsoraError, AttributeError):
            pass  # not the API's JSON (a proxy in front, say), or cut short
        retry_after = None
        value = resp.headers.get("Retry-After", "")
        if value.isascii() and value.isdigit() and int(value) > 0:
            retry_after = float(value)
        return api_error(
            resp.status_code,
            code,
            message or resp.reason_phrase or f"HTTP {resp.status_code}",
            request_id or resp.headers.get("X-Request-ID", ""),
            retry_after,
        )
