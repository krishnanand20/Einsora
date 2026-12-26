"""The API's resources, as ``Einsora``'s attributes: ``client.workloads``, ``client.keys``, …"""

from __future__ import annotations

import re
import uuid
from collections import deque
from collections.abc import Iterator, Sequence
from datetime import date, timedelta
from email.message import Message
from typing import TYPE_CHECKING, Any, Final
from urllib.parse import quote

from ._errors import EinsoraError, WaitTimeoutError, WorkloadFailedError
from ._parse import ResponseError, parse, parse_items
from .types import (
    Access,
    ActivityEntry,
    ActivityPage,
    EndpointKey,
    Event,
    Export,
    Invite,
    Machine,
    Member,
    OutputChunk,
    OutputPage,
    RequestsReport,
    Team,
    TeamsUsageReport,
    UsageReport,
    Workload,
)
from .types import Quotas as QuotasView

if TYPE_CHECKING:
    from ._client import Einsora


def _id(ref: object, what: str) -> str:
    """ref's ID, canonical, refusing anything that isn't one, so a path never carries more."""
    value = getattr(ref, "id", ref)
    try:
        return str(uuid.UUID(str(value)))
    except ValueError:
        raise EinsoraError(f"{value!r} is not a {what} ID") from None


def _workload_path(ref: str | Workload, suffix: str = "") -> str:
    return f"/v1/workloads/{_id(ref, 'workload')}{suffix}"


def _dates(start: date | str | None, end: date | str | None) -> dict[str, str]:
    """A report's period: dates (YYYY-MM-DD, both included); left out, this month so far."""
    out = {}
    for name, d in (("from", start), ("to", end)):
        if d is not None:
            out[name] = d.isoformat() if isinstance(d, date) else d
    return out


_WORKLOAD_EXPORT = re.compile(r"einsora-[a-z0-9-]{1,40}-[0-9a-f-]{36}\.json")
_ACTIVITY_EXPORT = re.compile(
    r"einsora-activity-[a-z0-9-]{1,40}-\d{4}-\d{2}-\d{2}-\d{4}-\d{2}-\d{2}\.json"
)


def _export(
    client: Einsora, path: str, params: dict[str, str], name: re.Pattern[str], default: str
) -> Export:
    """An export, byte for byte as the server sent it, checked to be JSON. The file name the
    server suggests is used only if it has the expected shape, so the server never chooses where
    it goes."""
    from ._client import MAX_EXPORT_BYTES, loads

    resp, deadline = client._send("GET", path, params=params)
    disposition = resp.headers.get("Content-Disposition", "")
    body = client._read(resp, MAX_EXPORT_BYTES, deadline)
    try:
        loads(body)
    except ResponseError:
        raise ResponseError("the server's export isn't valid JSON") from None
    msg = Message()
    msg["Content-Disposition"] = disposition
    suggested = msg.get_param("filename", header="Content-Disposition")
    filename = suggested if isinstance(suggested, str) and name.fullmatch(suggested) else default
    return Export(filename=filename, body=body)


class _Resource:
    def __init__(self, client: Einsora) -> None:
        self._c = client


# The shape of a workload's name, so only a name or an ID is ever looked up.
_NAME = re.compile(r"[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?")
# States a workload doesn't leave by itself.
_FINAL: Final = frozenset({"failed", "deleted"})


class Workloads(_Resource):
    """Notebooks, model endpoints, VMs, and CPU instances. Methods that take a workload take its
    ``Workload`` or its ID."""

    def list(self, *, include_deleted: bool = False) -> tuple[Workload, ...]:
        """The caller's workloads (a member's own; the team's, for its admins)."""
        params = {"include_deleted": "true"} if include_deleted else None
        return parse_items(
            Workload, self._c._json("GET", "/v1/workloads", params=params), "workloads"
        )

    def get(self, workload: str | Workload) -> Workload:
        """One workload, deleted or not. Another team's or member's is a NotFoundError."""
        data = self._c._json("GET", _workload_path(workload), params={"include_deleted": "true"})
        return parse(Workload, data)

    def find(self, name: str, *, include_deleted: bool = False) -> Workload:
        """The caller's one workload with this name (or ID). Names can repeat, so a name several
        share is refused, with their IDs. An endpoint's replicas share its name, which names the
        endpoint. With include_deleted, deleted ones are looked at too, after the others."""
        try:
            wid = str(uuid.UUID(name))
        except ValueError:
            wid = ""
        if wid:
            return self.get(wid)
        if not _NAME.fullmatch(name):
            raise EinsoraError(f"{name!r} is neither a workload's name nor its ID")
        live: list[Workload] = []
        deleted: list[Workload] = []
        for w in self.list(include_deleted=include_deleted):
            if w.name != name or w.replica_of:
                continue
            (deleted if w.state == "deleted" else live).append(w)
        found = live or deleted
        if not found:
            raise EinsoraError(f"you have no workload named {name!r}")
        if len(found) > 1:
            ids = ", ".join(w.id for w in found)
            raise EinsoraError(
                f"{len(found)} workloads are named {name!r}; use one of their IDs: {ids}"
            )
        return found[0]

    def launch(
        self,
        *,
        name: str,
        kind: str,
        image_id: str,
        gpu_class: str,
        gpu_count: int = 1,
        region: str | None = None,
        model_uri: str | None = None,
        ssh_public_key: str | None = None,
        fallback: Sequence[str] = (),
        fallback_after: timedelta | str | None = None,
        replicas: int | None = None,
    ) -> Workload:
        """Launches a workload. It starts pending: the controller places and starts it (``wait``).

        ``kind`` and ``image_id`` come from the catalog (``client.catalog()``). ``region`` left out
        is the catalog's default. ``model_uri`` is an endpoint's model, such as
        ``hf://org/model``; ``ssh_public_key``, a VM's. ``fallback`` lists other classes it may run
        on, in order, once it has waited ``fallback_after`` for its own (ADR-0037): nothing runs on
        another class unless it's listed. ``replicas`` is how many copies an endpoint runs.

        It's sent with an Idempotency-Key, so sending it again after a lost answer never launches
        it twice.
        """
        body: dict[str, Any] = {
            "name": name,
            "kind": kind,
            "image_id": image_id,
            "gpu_class": gpu_class,
            "gpu_count": gpu_count,
        }
        if region:
            body["region"] = region
        if model_uri:
            body["model_uri"] = model_uri
        if ssh_public_key:
            body["ssh_public_key"] = ssh_public_key
        if fallback:
            body["fallback"] = list(fallback)
        if fallback_after is not None:
            if isinstance(fallback_after, timedelta):
                fallback_after = f"{int(fallback_after.total_seconds())}s"
            body["fallback_after"] = fallback_after
        if replicas is not None:
            body["replicas"] = replicas
        return parse(Workload, self._c._json("POST", "/v1/workloads", body=body, idempotent=True))

    def _act(self, workload: str | Workload, suffix: str, body: object = None) -> Workload:
        data = self._c._json("POST", _workload_path(workload, suffix), body=body, idempotent=True)
        return parse(Workload, data)

    def stop(self, workload: str | Workload) -> Workload:
        """Stops a workload, releasing its GPUs; a notebook or VM keeps its disk. On an endpoint,
        its replicas stop too."""
        return self._act(workload, "/stop")

    def start(self, workload: str | Workload) -> Workload:
        """Queues a stopped or failed workload to run again."""
        return self._act(workload, "/start")

    def scale(self, workload: str | Workload, replicas: int) -> Workload:
        """Sets how many replicas an endpoint runs, itself included (1 to 8; ADR-0038)."""
        return self._act(workload, "/scale", {"replicas": replicas})

    def move_back(self, workload: str | Workload) -> Workload:
        """Restarts a workload that runs on a fallback on the class it asked for, once that has
        room (ADR-0039)."""
        return self._act(workload, "/move-back")

    def delete(self, workload: str | Workload) -> Workload:
        """Deletes a workload and everything it stored; its timeline and export stay."""
        return parse(Workload, self._c._json("DELETE", _workload_path(workload)))

    def events(self, workload: str | Workload) -> tuple[Event, ...]:
        """A workload's whole timeline, oldest first: every decision about it, with its reason."""
        data = self._c._json("GET", _workload_path(workload, "/events"))
        return parse_items(Event, data, "events")

    def logs(self, workload: str | Workload, *, after: int = 0, follow: bool = False) -> OutputPage:
        """A page of a workload's output after chunk ``after``. With ``follow``, the server waits a
        while for more when there's none yet."""
        params = {"after": str(after), "follow": "true" if follow else "false"}
        return parse(
            OutputPage, self._c._json("GET", _workload_path(workload, "/logs"), params=params)
        )

    def stream_logs(
        self, workload: str | Workload, *, after: int = 0, follow: bool = True
    ) -> LogStream:
        """A workload's output, chunk by chunk: what's kept, and, with ``follow``, what comes after,
        until you stop reading. The stream's ``notes`` say what isn't collected, or was lost or
        removed."""
        return LogStream(self, _id(workload, "workload"), after, follow)

    def export(self, workload: str | Workload) -> Export:
        """A workload's complete export (its settings, timeline, usage, and output), exactly as
        the server sent it. ``Export.save()`` writes it to a file only you can read."""
        wid = _id(workload, "workload")
        return _export(
            self._c,
            _workload_path(wid, "/export"),
            {},
            _WORKLOAD_EXPORT,
            f"einsora-workload-{wid}.json",
        )

    def access(self, workload: str | Workload) -> Access:
        """A running workload's address: a notebook's one-time link, an endpoint's API base URL
        (``…/v1``), for any OpenAI client with an endpoint key, or a VM's SSH address and ticket,
        which ``einsora ssh`` uses."""
        return parse(Access, self._c._json("POST", _workload_path(workload, "/access")))

    def wait(
        self,
        workload: str | Workload,
        state: str = "running",
        *,
        timeout: float = 900.0,
        poll_interval: float = 2.0,
    ) -> Workload:
        """Waits until a workload reaches ``state``, and returns it.

        Raises WorkloadFailedError, with the reason from its timeline, if it fails (and won't
        restart on its own) or is deleted first, and WaitTimeoutError after ``timeout`` seconds.
        """
        deadline = self._c._clock() + timeout
        while True:
            w = self.get(workload)
            if w.state == state:
                return w
            if w.state in _FINAL and not (w.state == "failed" and w.restart_at is not None):
                events = self.events(w)
                raise WorkloadFailedError(w, events[-1].reason if events else "")
            left = deadline - self._c._clock()
            if left <= 0:
                raise WaitTimeoutError(
                    f"workload {w.name} ({w.id}) is still {w.state} after {timeout:g}s, not {state}"
                )
            self._c._sleep(min(poll_interval, left))


class LogStream(Iterator[OutputChunk]):
    """A workload's output, chunk by chunk (``Workloads.stream_logs``). ``notes`` gathers, once
    each, what the server says isn't collected, or was lost or removed; ``next`` is where to read
    on from later."""

    def __init__(self, workloads: Workloads, workload_id: str, after: int, follow: bool) -> None:
        self._workloads = workloads
        self._id = workload_id
        self._follow = follow
        self._waiting = False
        self._done = False
        self._buffer: deque[OutputChunk] = deque()
        self.next = after
        self.notes: list[str] = []

    def __iter__(self) -> LogStream:
        return self

    def __next__(self) -> OutputChunk:
        while not self._buffer:
            if self._done:
                raise StopIteration
            page = self._workloads.logs(self._id, after=self.next, follow=self._waiting)
            self.notes.extend(n for n in page.notes if n not in self.notes)
            self._buffer.extend(page.items)
            self.next = page.next
            if page.items:
                self._waiting = False  # there may be more already: read on without waiting
            elif not self._follow or not page.collected:
                self._done = True
            else:
                self._waiting = True
        return self._buffer.popleft()


class Machines(_Resource):
    """The caller's own machines, as their agents registered them."""

    def list(self) -> tuple[Machine, ...]:
        return parse_items(Machine, self._c._json("GET", "/v1/machines"), "machines")

    def get(self, machine: str | Machine) -> Machine:
        return parse(Machine, self._c._json("GET", f"/v1/machines/{_id(machine, 'machine')}"))


class Keys(_Resource):
    """Endpoint keys (ADR-0032): each calls one endpoint's model API, and nothing else."""

    def list(self, endpoint: str | Workload) -> tuple[EndpointKey, ...]:
        return parse_items(
            EndpointKey, self._c._json("GET", _workload_path(endpoint, "/keys")), "keys"
        )

    def create(
        self,
        endpoint: str | Workload,
        name: str,
        *,
        expires_in_days: int = 90,
        requests_per_minute: int = 0,
    ) -> EndpointKey:
        """Makes a key for an endpoint, lasting ``expires_in_days`` (0: until revoked), limited to
        ``requests_per_minute`` (0: no limit; ADR-0034). Its ``key`` is shown only now."""
        body = {
            "name": name,
            "expires_in_days": expires_in_days,
            "requests_per_minute": requests_per_minute,
        }
        data = self._c._json("POST", _workload_path(endpoint, "/keys"), body=body)
        return parse(EndpointKey, data)

    def set_limit(
        self, endpoint: str | Workload, key: str | EndpointKey, requests_per_minute: int
    ) -> None:
        """Sets a key's rate limit (0: none)."""
        path = _workload_path(endpoint, f"/keys/{_id(key, 'key')}")
        self._c._json("PATCH", path, body={"requests_per_minute": requests_per_minute})

    def revoke(self, endpoint: str | Workload, key: str | EndpointKey) -> None:
        """Revokes a key, at once."""
        self._c._json("DELETE", _workload_path(endpoint, f"/keys/{_id(key, 'key')}"))


class Teams(_Resource):
    """Teams (ADR-0029): the owner sees and acts in every team, anyone else only their own."""

    def list(self) -> tuple[Team, ...]:
        return parse_items(Team, self._c._json("GET", "/v1/teams"), "teams")

    def create(self, slug: str, *, name: str = "", trusted: bool = False, gpus: int = 0) -> Team:
        """Creates a team; only the instance's owner can. ``gpus`` is how many of each class it may
        hold at once (0: the default). A trusted team is the owner's own people."""
        body = {"slug": slug, "name": name, "trusted": trusted, "gpus": gpus}
        return parse(Team, self._c._json("POST", "/v1/teams", body=body))


class Members(_Resource):
    """The accounts in the team, for its admins."""

    def list(self) -> tuple[Member, ...]:
        return parse_items(Member, self._c._json("GET", "/v1/members"), "members")

    def change(
        self, member: str | Member, *, role: str | None = None, disabled: bool | None = None
    ) -> Member:
        """Changes an account's role (member or admin), or disables it, ending its sessions and API
        tokens at once, or enables it again."""
        body: dict[str, Any] = {}
        if role is not None:
            body["role"] = role
        if disabled is not None:
            body["disabled"] = disabled
        return parse(
            Member, self._c._json("PATCH", f"/v1/members/{_id(member, 'member')}", body=body)
        )

    def set_limit(self, member: str | Member, gpu_class: str, max_gpus: int | None) -> None:
        """Gives an account its own cap on a class; None removes it (ADR-0030)."""
        path = f"/v1/members/{_id(member, 'member')}/quotas/{quote(gpu_class, safe='')}"
        if max_gpus is None:
            self._c._json("DELETE", path)
        else:
            self._c._json("PUT", path, body={"max_gpus": max_gpus})


class Invites(_Resource):
    """Invites into the team: one-time links, for its admins."""

    def list(self) -> tuple[Invite, ...]:
        return parse_items(Invite, self._c._json("GET", "/v1/invites"), "invites")

    def create(self, email: str, *, role: str = "member") -> Invite:
        """Invites someone as a member or admin. The invite's ``token`` is shown only now: send
        them ``client.invite_link(invite.token)``."""
        return parse(
            Invite, self._c._json("POST", "/v1/invites", body={"email": email, "role": role})
        )

    def revoke(self, invite: str | Invite) -> None:
        """Revokes an invite that hasn't been accepted."""
        self._c._json("DELETE", f"/v1/invites/{_id(invite, 'invite')}")


class _Unchanged:
    def __repr__(self) -> str:
        return "UNCHANGED"


UNCHANGED: Final = _Unchanged()


class Quotas(_Resource):
    """GPU limits (ADR-0030): the team's quota per class, a cap per person, and accounts' own."""

    def get(self) -> QuotasView:
        return parse(QuotasView, self._c._json("GET", "/v1/quotas"))

    def set(
        self,
        gpu_class: str,
        *,
        max_gpus: int | None = None,
        per_person_max_gpus: int | _Unchanged | None = UNCHANGED,
    ) -> None:
        """Changes the team's limits on a class: its quota (``max_gpus``, the instance's owner
        only), and the cap per person (None removes it). What's left out is unchanged."""
        body: dict[str, Any] = {}
        if max_gpus is not None:
            body["max_gpus"] = max_gpus
        if not isinstance(per_person_max_gpus, _Unchanged):
            body["per_person_max_gpus"] = per_person_max_gpus
        self._c._json("PATCH", f"/v1/quotas/{quote(gpu_class, safe='')}", body=body)


class Usage(_Resource):
    """Usage reports: hours and GPU-hours of what ran, and model requests; never money. Periods
    are dates (``date`` or ``YYYY-MM-DD``, both included); left out, this month so far."""

    def report(self, start: date | str | None = None, end: date | str | None = None) -> UsageReport:
        """The caller's usage: their own, or, for the team's admins, the team's, by person."""
        return parse(UsageReport, self._c._json("GET", "/v1/usage", params=_dates(start, end)))

    def teams(
        self, start: date | str | None = None, end: date | str | None = None
    ) -> TeamsUsageReport:
        """Every team's usage, per class, for the instance's owner."""
        data = self._c._json("GET", "/v1/usage/teams", params=_dates(start, end))
        return parse(TeamsUsageReport, data)

    def requests(
        self, start: date | str | None = None, end: date | str | None = None
    ) -> RequestsReport:
        """Model requests to the caller's endpoints, per endpoint and credential (ADR-0033)."""
        data = self._c._json("GET", "/v1/usage/requests", params=_dates(start, end))
        return parse(RequestsReport, data)


class Activity(_Resource):
    """The team's activity log (ADR-0031): what people did through the API, refused actions too.
    Admins read the team's; members their own."""

    def list(
        self, *, before: int = 0, limit: int = 0, user: str | Member | None = None
    ) -> ActivityPage:
        """A page of the log, newest first: ``limit`` entries (0: the server's default), older than
        entry ``before``, of one member when ``user`` is given."""
        params: dict[str, str] = {}
        if before:
            params["before"] = str(before)
        if limit:
            params["limit"] = str(limit)
        if user is not None:
            params["user"] = _id(user, "member")
        return parse(ActivityPage, self._c._json("GET", "/v1/activity", params=params))

    def entries(self, *, user: str | Member | None = None) -> Iterator[ActivityEntry]:
        """Every entry, newest first, a page at a time."""
        before = 0
        while True:
            page = self.list(before=before, user=user)
            yield from page.items
            if not page.next_before:
                return
            before = page.next_before

    def export(self, start: date | str | None = None, end: date | str | None = None) -> Export:
        """The whole log over a period, exactly as the server sent it."""
        return _export(
            self._c,
            "/v1/activity/export",
            _dates(start, end),
            _ACTIVITY_EXPORT,
            "einsora-activity.json",
        )
