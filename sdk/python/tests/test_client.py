"""The client's rules, against a mock transport: configuration, retries, errors, and parsing."""

from __future__ import annotations

import json
import time
from collections.abc import Callable, Iterator
from datetime import UTC, datetime, timedelta
from pathlib import Path

import httpx
import pytest

import einsora
from einsora import Einsora
from einsora.types import Workload

WID = "01a28f39-63e7-7290-95b7-4f279bcb67ce"
WORKLOAD = {
    "id": WID,
    "name": "nb",
    "kind": "notebook",
    "state": "running",
    "image_id": "pytorch-notebook",
    "gpu_class": "l40s-48gb",
    "gpu_count": 1,
    "created_at": "2026-12-19T16:53:52.743167123Z",
    "updated_at": "2026-12-19T16:53:52Z",
    "region": "local",
}

Handler = Callable[[httpx.Request], httpx.Response]


class Recorder:
    """A mock server: answers come from a list, in order, and requests are kept."""

    def __init__(self, *answers: httpx.Response | Handler | Exception) -> None:
        self.answers: Iterator[httpx.Response | Handler | Exception] = iter(answers)
        self.requests: list[httpx.Request] = []
        self.sleeps: list[float] = []

    def __call__(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        answer = next(self.answers)
        if isinstance(answer, Exception):
            raise answer
        return answer(request) if callable(answer) else answer


def client(rec: Recorder, url: str = "http://127.0.0.1:8080", **kw: object) -> Einsora:
    http = httpx.Client(transport=httpx.MockTransport(rec))
    c = Einsora(url, http_client=http, environ={}, **kw)  # type: ignore[arg-type]
    c._sleep = rec.sleeps.append
    return c


def ok(body: object, status: int = 200, **headers: str) -> httpx.Response:
    return httpx.Response(status, json=body, headers=headers)


def err(status: int, code: str = "", message: str = "", **headers: str) -> httpx.Response:
    body = {"error": {"code": code, "message": message, "request_id": "req-1"}}
    return httpx.Response(status, json=body, headers=headers)


# Configuration.


def test_settings_come_from_the_environment_unless_given() -> None:
    env = {
        "EINSORA_API_URL": "https://gpu.example.com/",
        "EINSORA_TOKEN": "tsk_a",
        "EINSORA_TEAM": "lab",
    }
    c = Einsora(environ=env)
    assert (c.base_url, c._token, c.team) == ("https://gpu.example.com", "tsk_a", "lab")
    c = Einsora("https://other.example.com", token="tsk_b", team="", environ=env)
    assert (c.base_url, c._token, c.team) == ("https://other.example.com", "tsk_b", "")
    assert Einsora(environ={}).base_url == "http://127.0.0.1:8080"


@pytest.mark.parametrize(
    ("url", "insecure", "allowed"),
    [
        ("https://gpu.example.com", False, True),
        ("http://127.0.0.1:8080", False, True),
        ("http://[::1]:8080", False, True),
        ("http://localhost:8080", False, True),
        ("http://192.168.1.20:8080", False, False),
        ("http://gpu.example.com", False, False),
        ("http://gpu.example.com", True, True),
    ],
)
def test_a_token_never_crosses_plain_http_to_another_machine(
    url: str, insecure: bool, allowed: bool
) -> None:
    if allowed:
        Einsora(url, token="tsk_a", insecure_http=insecure, environ={})
    else:
        with pytest.raises(einsora.EinsoraError, match="plain HTTP"):
            Einsora(url, token="tsk_a", insecure_http=insecure, environ={})
    Einsora(url, environ={})  # without a token, there's nothing to protect
    insecure_env = {"EINSORA_INSECURE_HTTP": "true", "EINSORA_TOKEN": "tsk_a"}
    Einsora(url, environ=insecure_env)


def test_the_token_is_never_shown() -> None:
    c = Einsora("https://gpu.example.com", token="tsk_secret", team="lab", environ={})
    assert "tsk_secret" not in repr(c)
    with pytest.raises(einsora.EinsoraError):
        Einsora("ftp://gpu.example.com", environ={})


def test_requests_carry_the_token_team_and_a_key_only_where_safe() -> None:
    rec = Recorder(ok(WORKLOAD), ok(WORKLOAD, 201), ok(WORKLOAD), ok({"id": "k", "name": "x"}, 201))
    c = client(rec, token="tsk_a", team="lab")
    c.workloads.get(WID)
    c.workloads.launch(name="nb", kind="notebook", image_id="i", gpu_class="l40s-48gb")
    c.workloads.stop(WID)
    c.keys.create(WID, "app")
    get, launch, stop, key = rec.requests
    assert get.headers["Authorization"] == "Bearer tsk_a"
    assert get.headers["X-Einsora-Team"] == "lab"
    assert get.headers["User-Agent"] == f"einsora-python/{einsora.__version__}"
    assert get.url.params["include_deleted"] == "true"
    assert "Idempotency-Key" not in get.headers and "Idempotency-Key" not in key.headers
    assert launch.headers["Idempotency-Key"] != stop.headers["Idempotency-Key"]
    assert json.loads(launch.content) == {
        "name": "nb",
        "kind": "notebook",
        "image_id": "i",
        "gpu_class": "l40s-48gb",
        "gpu_count": 1,
    }


def test_launch_sends_only_what_was_given() -> None:
    rec = Recorder(ok(WORKLOAD, 201))
    client(rec).workloads.launch(
        name="ep",
        kind="endpoint",
        image_id="gguf-endpoint",
        gpu_class="l40s-48gb",
        model_uri="hf://org/model-GGUF:Q4_K_M",
        fallback=("cpu-4c-16g",),
        fallback_after=timedelta(minutes=10),
        replicas=2,
    )
    body = json.loads(rec.requests[0].content)
    assert body["fallback"] == ["cpu-4c-16g"] and body["fallback_after"] == "600s"
    assert body["replicas"] == 2 and "region" not in body and "ssh_public_key" not in body


def test_only_ids_reach_a_path() -> None:
    rec = Recorder()
    c = client(rec)
    for bad in ("../machines", "nb", WID + "/stop", ""):
        with pytest.raises(einsora.EinsoraError, match="not a workload ID"):
            c.workloads.get(bad)
    with pytest.raises(einsora.EinsoraError, match="not a key ID"):
        c.keys.revoke(WID, "../../tokens/x")
    assert rec.requests == []


# Retries (ADR-0037).


def test_a_read_is_sent_again_when_the_server_is_busy() -> None:
    rec = Recorder(
        err(503, "unavailable", "busy", **{"Retry-After": "2"}),
        httpx.ConnectError("refused"),
        ok(WORKLOAD),
    )
    assert client(rec).workloads.get(WID).id == WID
    assert len(rec.requests) == 3
    first, second = rec.sleeps
    assert first >= 2  # never sooner than Retry-After
    assert 0 <= second <= 1.0  # full jitter, up to a doubling bound


def test_a_change_with_a_key_is_sent_again_with_the_same_key() -> None:
    rec = Recorder(httpx.ReadError("lost"), err(409, "idempotency_key_in_use"), ok(WORKLOAD, 202))
    client(rec).workloads.stop(WID)
    keys = {r.headers["Idempotency-Key"] for r in rec.requests}
    assert len(rec.requests) == 3 and len(keys) == 1


def test_a_change_without_a_key_is_never_sent_twice() -> None:
    rec = Recorder(err(503, "unavailable", "busy"))
    with pytest.raises(einsora.InternalServerError):
        client(rec).keys.create(WID, "app")
    rec = Recorder(httpx.ReadError("lost"))
    with pytest.raises(einsora.APIConnectionError):
        client(rec).keys.create(WID, "app")
    assert len(rec.requests) == 1


@pytest.mark.parametrize("status", [400, 401, 403, 404, 409, 422, 500])
def test_answers_that_wont_change_are_not_sent_again(status: int) -> None:
    rec = Recorder(err(status, "x"))
    with pytest.raises(einsora.APIError):
        client(rec).workloads.get(WID)
    assert len(rec.requests) == 1


def test_retries_stop_at_max_attempts_and_a_long_retry_after() -> None:
    rec = Recorder(*[err(503)] * 4)
    with pytest.raises(einsora.InternalServerError):
        client(rec).workloads.get(WID)
    assert len(rec.requests) == 4
    rec = Recorder(err(503), err(503))
    with pytest.raises(einsora.InternalServerError):
        client(rec, max_attempts=2).workloads.get(WID)
    assert len(rec.requests) == 2
    rec = Recorder(err(429, "too_many_requests", "slow down", **{"Retry-After": "60"}))
    with pytest.raises(einsora.RateLimitError) as e:
        client(rec).workloads.get(WID)
    assert e.value.retry_after == 60 and "wait 60s" in str(e.value) and len(rec.requests) == 1


def test_a_redirect_is_not_followed() -> None:
    rec = Recorder(httpx.Response(302, headers={"Location": "http://evil.example.com/"}))
    with pytest.raises(einsora.APIError) as e:
        client(rec, token="tsk_a").workloads.get(WID)
    assert e.value.status == 302 and len(rec.requests) == 1


# Errors.


@pytest.mark.parametrize(
    ("status", "cls"),
    [
        (400, einsora.BadRequestError),
        (401, einsora.AuthenticationError),
        (403, einsora.PermissionDeniedError),
        (404, einsora.NotFoundError),
        (409, einsora.ConflictError),
        (422, einsora.UnprocessableEntityError),
        (429, einsora.RateLimitError),
        (502, einsora.InternalServerError),
        (418, einsora.APIError),
    ],
)
def test_errors_by_status(status: int, cls: type[einsora.APIError]) -> None:
    rec = Recorder(err(status, "some_code", "what went wrong"))
    with pytest.raises(cls) as e:
        client(rec, max_attempts=1).workloads.get(WID)
    assert type(e.value) is cls
    assert (e.value.status, e.value.code, e.value.message, e.value.request_id) == (
        status,
        "some_code",
        "what went wrong",
        "req-1",
    )


def test_an_error_without_the_apis_json_still_says_what_it_can() -> None:
    rec = Recorder(
        httpx.Response(502, text="<html>bad gateway</html>", headers={"X-Request-ID": "r-9"})
    )
    with pytest.raises(einsora.InternalServerError) as e:
        client(rec, max_attempts=1).workloads.get(WID)
    assert (e.value.message, e.value.request_id) == ("Bad Gateway", "r-9")


def test_server_text_in_an_error_cant_drive_a_terminal() -> None:
    rec = Recorder(err(400, "bad\x1b[2J", "no\x1b]0;title\x07pe"))
    with pytest.raises(einsora.BadRequestError) as e:
        client(rec).workloads.get(WID)
    assert "\x1b" not in str(e.value) and "\x07" not in str(e.value)
    assert e.value.message == "no\x1b]0;title\x07pe"  # the attribute keeps it exactly


# Parsing.


def test_the_servers_json_is_kept_whole() -> None:
    rec = Recorder(ok({**WORKLOAD, "new_field": {"a": 1}, "fallback": None}))
    w = client(rec).workloads.get(WID)
    assert w.raw["new_field"] == {"a": 1} and w.fallback == ()
    assert w.created_at == datetime(2026, 12, 19, 16, 53, 52, 743167, tzinfo=UTC)
    assert w.restart_at is None and w.replicas == 0


@pytest.mark.parametrize(
    "bad",
    [
        {"gpu_count": "1"},
        {"gpu_count": True},
        {"name": 5},
        {"created_at": "yesterday"},
        {"created_at": "2026-12-19T16:53:52"},
        {"fallback": "a"},
    ],
)
def test_a_value_of_the_wrong_type_is_an_error(bad: dict[str, object]) -> None:
    rec = Recorder(ok({**WORKLOAD, **bad}))
    with pytest.raises(einsora.ResponseError):
        client(rec).workloads.get(WID)


def test_an_answer_that_isnt_json_is_an_error() -> None:
    rec = Recorder(httpx.Response(200, text="<html>"))
    with pytest.raises(einsora.ResponseError):
        client(rec).workloads.get(WID)


# Exports.


def test_an_export_is_kept_byte_for_byte_with_a_safe_name(tmp_path: Path) -> None:
    body = b'{"format": "einsora-export/1",  "x": 1}'
    good = f'attachment; filename="einsora-nb-{WID}.json"'
    rec = Recorder(
        httpx.Response(200, content=body, headers={"Content-Disposition": good}),
        httpx.Response(
            200,
            content=body,
            headers={"Content-Disposition": 'attachment; filename="../../.bashrc"'},
        ),
        httpx.Response(200, content=b"not json"),
    )
    c = client(rec)
    export = c.workloads.export(WID)
    assert (export.filename, export.body) == (f"einsora-nb-{WID}.json", body)
    assert c.workloads.export(WID).filename == f"einsora-workload-{WID}.json"
    with pytest.raises(einsora.ResponseError):
        c.workloads.export(WID)
    link = tmp_path / export.filename
    link.symlink_to(tmp_path / "elsewhere")
    with pytest.raises(OSError):
        export.save(tmp_path)  # never through a link
    assert not (tmp_path / "elsewhere").exists()


def test_an_export_too_large_is_refused(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr("einsora._client.MAX_EXPORT_BYTES", 10)
    rec = Recorder(httpx.Response(200, content=b'{"a": "0123456789"}'))
    with pytest.raises(einsora.ResponseError, match="larger"):
        client(rec).workloads.export(WID)


# Waiting, following output, and finding by name.


def workload(**fields: object) -> dict[str, object]:
    return {**WORKLOAD, **fields}


def test_wait_returns_once_its_there_and_says_why_it_failed() -> None:
    rec = Recorder(
        ok(workload(state="pending")), ok(workload(state="queued")), ok(workload(state="running"))
    )
    assert client(rec).workloads.wait(WID, poll_interval=1).state == "running"
    assert rec.sleeps == [1, 1]

    event = {
        "id": 3,
        "from": "provisioning",
        "to": "failed",
        "reason": "the image failed to start",
        "at": "2026-12-19T16:53:52Z",
    }
    rec = Recorder(ok(workload(state="failed")), ok({"items": [event]}))
    with pytest.raises(einsora.WorkloadFailedError) as e:
        client(rec).workloads.wait(WID)
    assert e.value.reason == "the image failed to start" and "failed" in str(e.value)


def test_wait_keeps_waiting_for_a_replica_that_restarts_on_its_own() -> None:
    restarting = workload(state="failed", restart_at="2026-12-19T16:54:02Z")
    rec = Recorder(ok(restarting), ok(workload(state="running")))
    assert client(rec).workloads.wait(WID).state == "running"


def test_wait_gives_up_after_its_timeout() -> None:
    rec = Recorder(*[ok(workload(state="queued"))] * 3)
    c = client(rec)
    now = [0.0]
    c._clock = lambda: now[0]
    c._sleep = lambda s: now.__setitem__(0, now[0] + s)
    with pytest.raises(einsora.WaitTimeoutError) as e:
        c.workloads.wait(WID, timeout=4, poll_interval=2)
    assert isinstance(e.value, TimeoutError) and "still queued" in str(e.value)


def test_stream_logs_reads_on_and_notes_each_thing_once() -> None:
    chunk = {"id": 1, "stream": "stdout", "at": "2026-12-19T16:53:52Z", "text": "hello\n"}
    rec = Recorder(
        ok({"items": [chunk], "next": 1, "collected": True, "notes": ["older output expired"]}),
        ok({"items": [], "next": 1, "collected": True, "notes": ["older output expired"]}),
        ok(
            {
                "items": [{**chunk, "id": 2, "text": "bye\n"}],
                "next": 2,
                "collected": True,
                "notes": [],
            }
        ),
    )
    stream = client(rec).workloads.stream_logs(WID)
    assert [next(stream).text, next(stream).text] == ["hello\n", "bye\n"]
    assert stream.notes == ["older output expired"] and stream.next == 2
    follows = [r.url.params["follow"] for r in rec.requests]
    assert follows == ["false", "false", "true"]  # waits only once it has caught up

    rec = Recorder(ok({"items": [], "next": 0, "collected": False, "notes": ["not collected"]}))
    stream = client(rec).workloads.stream_logs(WID)
    assert list(stream) == [] and stream.notes == ["not collected"]


def test_find_by_name() -> None:
    other = "01a28f39-63e7-7290-95b7-4f279bcb67cf"
    items = [
        workload(),
        workload(id=other, name="ep", kind="endpoint"),
        workload(id="01a28f39-63e7-7290-95b7-4f279bcb67d0", name="ep", replica_of=other, replica=2),
        workload(id="01a28f39-63e7-7290-95b7-4f279bcb67d1", name="twin"),
        workload(id="01a28f39-63e7-7290-95b7-4f279bcb67d2", name="twin"),
    ]
    rec = Recorder(*[ok({"items": items})] * 4)
    c = client(rec)
    assert c.workloads.find("ep").id == other  # the endpoint, not its replica
    with pytest.raises(einsora.EinsoraError, match="2 workloads are named"):
        c.workloads.find("twin")
    with pytest.raises(einsora.EinsoraError, match="no workload named"):
        c.workloads.find("none")
    with pytest.raises(einsora.EinsoraError, match="neither"):
        c.workloads.find("Not A Name")
    assert isinstance(c.workloads.find("nb"), Workload)


def test_quota_changes_send_only_what_changes() -> None:
    rec = Recorder(*[ok({})] * 3)
    c = client(rec)
    c.quotas.set("l40s-48gb", max_gpus=4)
    c.quotas.set("l40s-48gb", per_person_max_gpus=None)
    c.quotas.set("a b", per_person_max_gpus=2)
    bodies = [json.loads(r.content) for r in rec.requests]
    assert bodies == [{"max_gpus": 4}, {"per_person_max_gpus": None}, {"per_person_max_gpus": 2}]
    assert rec.requests[2].url.raw_path == b"/v1/quotas/a%20b"


def test_activity_entries_reads_every_page() -> None:
    entry = {"id": 3, "at": "2026-12-19T16:53:52Z", "action": "workload.launch", "status": 201}
    rec = Recorder(
        ok({"items": [entry, {**entry, "id": 2}], "next_before": 2}),
        ok({"items": [{**entry, "id": 1}]}),
    )
    assert [e.id for e in client(rec).activity.entries()] == [3, 2, 1]
    assert rec.requests[1].url.params["before"] == "2"


# What the review of ADR-0042 found.


def test_a_url_with_a_user_or_password_is_refused_without_showing_it() -> None:
    for url in ("https://me:hunter2@gpu.example.com", "https://me@gpu.example.com"):
        with pytest.raises(einsora.EinsoraError) as e:
            Einsora(url, environ={})
        assert "hunter2" not in str(e.value) and "me@" not in str(e.value)


@pytest.mark.parametrize(
    ("url", "proxied"),
    [
        ("http://127.0.0.1:8080", False),
        ("http://localhost:8080", False),
        ("http://[::1]:8080", False),
        ("https://gpu.example.com", True),
    ],
)
def test_plain_http_to_this_machine_never_goes_through_a_proxy(
    monkeypatch: pytest.MonkeyPatch, url: str, proxied: bool
) -> None:
    monkeypatch.setenv("HTTP_PROXY", "http://proxy.invalid:3128")
    monkeypatch.setenv("HTTPS_PROXY", "http://proxy.invalid:3128")
    c = Einsora(url, token="tsk_a", environ={})
    transport = c._http._transport_for_url(httpx.URL(url + "/v1/auth/me"))
    assert (transport is not c._http._transport) == proxied


def test_a_retry_after_that_isnt_ascii_digits_is_ignored() -> None:
    body = {"error": {"code": "unavailable", "message": "busy"}}
    # The byte 0xB2, which httpx reads as Latin-1: a superscript two, a digit to str.isdigit.
    busy = httpx.Response(503, json=body, headers=[(b"Retry-After", b"\xb2")])
    assert busy.headers["Retry-After"].isdigit()
    rec = Recorder(busy, ok(WORKLOAD))
    assert client(rec).workloads.get(WID).id == WID
    assert len(rec.requests) == 2 and rec.sleeps[0] <= 0.5


@pytest.mark.parametrize(
    "body",
    [
        b"[" * 100_000 + b"]" * 100_000,  # deeper than Python's recursion limit, before 3.14
        b"[" * 10_001 + b"]" * 10_001,  # deeper than Go reads
        b'{"a": ' * 10_001 + b"1" + b"}" * 10_001,
        b'{"id": NaN}',
        b"\xef\xbb\xbf{}",  # a byte-order mark
        '{"name": "é"}'.encode("utf-16"),
    ],
)
def test_json_go_would_refuse_is_refused(body: bytes) -> None:
    rec = Recorder(httpx.Response(200, content=body), httpx.Response(200, content=body))
    c = client(rec)
    with pytest.raises(einsora.ResponseError):
        c.workloads.get(WID)
    with pytest.raises(einsora.ResponseError):
        c.workloads.export(WID)


def test_an_answer_that_drips_ends_at_the_timeout() -> None:
    def drip() -> Iterator[bytes]:
        for _ in range(50):
            time.sleep(0.02)
            yield b" "

    rec = Recorder(lambda _: httpx.Response(200, content=drip()))
    with pytest.raises(einsora.APIConnectionError, match="took longer than"):
        client(rec, timeout=0.1).workloads.get(WID)
