"""What the API returns, as frozen dataclasses.

Every one keeps the server's JSON, whole, in ``raw``: a field a newer server sends that this SDK
doesn't know yet is there. Times are timezone-aware ``datetime``s in UTC. Field names are the API's.
"""

from __future__ import annotations

import os
from dataclasses import dataclass, field
from datetime import UTC, datetime
from pathlib import Path
from typing import Any

__all__ = [
    "Accelerator",
    "Access",
    "AccountLimit",
    "ActivityEntry",
    "ActivityPage",
    "AgentCertificate",
    "Catalog",
    "EndpointKey",
    "Event",
    "Export",
    "GPUClass",
    "Image",
    "Invite",
    "Machine",
    "Me",
    "Member",
    "OutputChunk",
    "OutputPage",
    "Quota",
    "Quotas",
    "Region",
    "RequestsReport",
    "RequestsRow",
    "Runtime",
    "Team",
    "TeamLimit",
    "TeamUsage",
    "TeamsUsageReport",
    "UsageReport",
    "UsageRow",
    "Workload",
    "YourLimit",
]


# The default for a time the server left out (it never leaves out the ones that have it).
_EPOCH = datetime(1970, 1, 1, tzinfo=UTC)


# Who's calling.


@dataclass(frozen=True)
class Me:
    """The caller: ``tenant`` is the team requests act in, and ``role`` is owner, admin, or
    member."""

    subject: str = ""
    email: str = ""
    tenant: str = ""
    role: str = ""
    auth_mode: str = ""  # local, oidc, or dev
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


# The catalog: what can be launched, and where.


@dataclass(frozen=True)
class Region:
    """Where workloads run and their data stays."""

    id: str = ""
    display_name: str = ""
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class GPUClass:
    """A kind of accelerator a workload asks for, or a CPU class (``vram_gb`` 0)."""

    id: str = ""
    display_name: str = ""
    accelerator: str = ""
    vram_gb: int = 0
    supports_vm: bool = False
    regions: tuple[str, ...] = ()
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class Runtime:
    """How an image runs on some accelerators: for an endpoint, its server and model format."""

    accelerators: tuple[str, ...] = ()
    server: str = ""
    model_format: str = ""
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class Image:
    """Something to launch."""

    id: str = ""
    display_name: str = ""
    kind: str = ""  # notebook, endpoint, vm, or cpu
    description: str = ""
    ssh_user: str = ""  # the user a VM image logs in as
    runtimes: tuple[Runtime, ...] = ()
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class Catalog:
    """What this installation offers the caller. The first region is the default."""

    regions: tuple[Region, ...] = ()
    gpu_classes: tuple[GPUClass, ...] = ()
    images: tuple[Image, ...] = ()
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


# Workloads.


@dataclass(frozen=True)
class Workload:
    """A notebook, model endpoint, VM, or CPU instance.

    ``gpu_class`` is the class asked for; ``placed_class`` is the one it runs on, which differs
    only on a fallback it accepted (``fallback``). An endpoint runs ``replicas`` copies; each other
    copy is a workload with ``replica_of`` (its endpoint's ID) and its number, ``replica``.
    ``restart_at`` is when a failed replica starts again on its own (ADR-0040).
    """

    id: str = ""
    name: str = ""
    kind: str = ""
    state: str = (
        ""  # pending, queued, provisioning, running, stopping, stopped, failed, deleting, deleted
    )
    image_id: str = ""
    gpu_class: str = ""
    gpu_count: int = 0
    created_at: datetime = _EPOCH
    updated_at: datetime = _EPOCH
    created_by: str = ""
    region: str = ""
    placed_class: str = ""
    machine_id: str = ""
    driver: str = ""
    fallback: tuple[str, ...] = ()
    fallback_after: str = ""
    replicas: int = 0
    replica_of: str = ""
    replica: int = 0
    replaces: str = ""
    restarting: bool = False
    restarts: int = 0
    restart_at: datetime | None = None
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class Event:
    """An entry in a workload's timeline: a change of state, or a note (``from_`` and ``to`` equal),
    with the reason for it."""

    id: int = 0
    from_: str = field(default="", metadata={"json": "from"})
    to: str = ""
    reason: str = ""
    at: datetime = _EPOCH
    attempt: int = 0
    placed_class: str = ""
    machine_id: str = ""
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class OutputChunk:
    """A piece of a workload's output, from ``stdout`` or ``stderr``, or a note from Einsora
    (stream ``einsora``), such as output that was lost. ``redactions`` counts credentials
    removed."""

    id: int = 0
    stream: str = ""
    at: datetime = _EPOCH
    text: str = ""
    redactions: int = 0
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class OutputPage:
    """A page of a workload's output. ``next`` is where to read on from; ``notes`` say what isn't
    collected, or was lost or removed."""

    items: tuple[OutputChunk, ...] = ()
    next: int = 0
    collected: bool = False
    notes: tuple[str, ...] = ()
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class Access:
    """A running workload's address: a notebook's one-time link (``expires_at``), an endpoint's API
    base URL, which takes an endpoint key or API token on every request, or where a VM's SSH
    connections go, each with a one-time ``ticket``. To log in to a VM, use ``einsora ssh``."""

    url: str = ""
    ticket: str = field(default="", repr=False)
    expires_at: datetime | None = None
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class Export:
    """A workload's complete export, exactly as the server sent it, and the file name it
    suggests."""

    filename: str
    body: bytes = field(repr=False)

    def save(self, directory: str | os.PathLike[str] = ".") -> Path:
        """Writes the export into directory, readable by its owner only. It never replaces a file
        or follows a link, as ``einsora export`` doesn't."""
        path = Path(directory) / self.filename
        flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, "O_NOFOLLOW", 0)
        fd = os.open(path, flags, 0o600)
        with os.fdopen(fd, "wb") as f:
            f.write(self.body)
        return path


# Machines.


@dataclass(frozen=True)
class Accelerator:
    """A machine's GPUs of one model, as its agent reported them; ``memory_mib`` is per device.
    ``gpu_class`` is the class they run as there (ADR-0044); empty when none the team may launch
    takes them."""

    kind: str = ""
    model: str = ""
    count: int = 0
    memory_mib: int = 0
    gpu_class: str = ""
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class AgentCertificate:
    """The certificate a machine's agent joined with (ADR-0027)."""

    status: str = ""
    expires_at: datetime = _EPOCH
    revoked_at: datetime | None = None
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class Machine:
    """One of the caller's machines. ``status`` is online when its agent was seen lately, and
    ``workloads`` how many of the caller's workloads hold it now."""

    id: str = ""
    name: str = ""
    region: str = ""
    os: str = ""
    arch: str = ""
    cpus: int = 0
    memory_mib: int = 0
    accelerators: tuple[Accelerator, ...] = ()
    sharing: str = ""
    status: str = ""
    last_seen_at: datetime | None = None
    workloads: int = 0
    created_at: datetime = _EPOCH
    agent_certificate: AgentCertificate | None = None
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


# Endpoint keys.


@dataclass(frozen=True)
class EndpointKey:
    """A key that calls one endpoint's model API, and nothing else (ADR-0032). ``key`` is set only
    in the answer that makes it. ``requests_per_minute`` is its rate limit; 0 for none."""

    id: str = ""
    name: str = ""
    prefix: str = ""
    created_by: str = ""
    created_at: datetime = _EPOCH
    expires_at: datetime | None = None
    last_used_at: datetime | None = None
    revoked_at: datetime | None = None
    requests_per_minute: int = 0
    key: str = field(default="", repr=False)
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


# Teams, members, and invites (ADR-0029).


@dataclass(frozen=True)
class Team:
    """A team: ``tier`` is trusted (the owner's own people) or untrusted (invited)."""

    slug: str = ""
    name: str = ""
    tier: str = ""
    created_at: datetime = _EPOCH
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class Member:
    """An account in the team."""

    id: str = ""
    email: str = ""
    role: str = ""
    created_at: datetime = _EPOCH
    disabled_at: datetime | None = None
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class Invite:
    """An invite into the team. ``token`` is set only in the answer that makes it; the link to send
    is ``Einsora.invite_link(token)``."""

    id: str = ""
    email: str = ""
    role: str = ""
    created_at: datetime = _EPOCH
    expires_at: datetime = _EPOCH
    accepted_at: datetime | None = None
    revoked_at: datetime | None = None
    token: str = field(default="", repr=False)
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


# GPU limits (ADR-0030).


@dataclass(frozen=True)
class TeamLimit:
    """The team's quota on a class, and how many GPUs everyone in it holds."""

    max_gpus: int = 0
    in_use: int = 0
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class YourLimit:
    """The caller's own cap on a class (``None``: none beyond the team's); ``own`` when it's set
    for this account rather than the team's cap per person."""

    max_gpus: int | None = None
    own: bool = False
    in_use: int = 0
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class Quota:
    """One class's limits in the team."""

    gpu_class: str = ""
    team: TeamLimit = field(default_factory=TeamLimit)
    per_person_max_gpus: int | None = None
    you: YourLimit | None = None
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class AccountLimit:
    """One account's own cap on a class (the team's admins see them)."""

    user_id: str = ""
    email: str = ""
    gpu_class: str = ""
    max_gpus: int = 0
    in_use: int = 0
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class Quotas:
    """The team's limits, per class, and accounts' own caps."""

    items: tuple[Quota, ...] = ()
    accounts: tuple[AccountLimit, ...] = ()
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


# Usage reports: hours of what ran, never money (ADR-0011, ADR-0030).


@dataclass(frozen=True)
class UsageRow:
    """What one account ran of one class in one region. ``user_id`` is empty for workloads made
    without a local account."""

    user_id: str = ""
    email: str = ""
    gpu_class: str = ""
    region: str = ""
    workloads: int = 0
    seconds: int = 0
    gpu_seconds: int = 0
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class UsageReport:
    """Usage over ``from_`` to ``to`` (not included)."""

    from_: datetime = field(default=_EPOCH, metadata={"json": "from"})
    to: datetime = _EPOCH
    items: tuple[UsageRow, ...] = ()
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class TeamUsage:
    """What one team ran of one class."""

    team: Team = field(default_factory=Team)
    gpu_class: str = ""
    workloads: int = 0
    seconds: int = 0
    gpu_seconds: int = 0
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class TeamsUsageReport:
    """Every team's usage, for the instance's owner."""

    from_: datetime = field(default=_EPOCH, metadata={"json": "from"})
    to: datetime = _EPOCH
    items: tuple[TeamUsage, ...] = ()
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class RequestsRow:
    """One endpoint's model requests through one credential (ADR-0033): ``via`` is endpoint_key or
    token. Tokens are as the model server reported them; ``unreported`` counts requests that
    reported none, and ``limited`` those a key's rate limit refused."""

    workload_id: str = ""
    workload: str = ""
    via: str = ""
    key_id: str = ""
    key_name: str = ""
    key_prefix: str = ""
    account: str = ""
    requests: int = 0
    errors: int = 0
    prompt_tokens: int = 0
    completion_tokens: int = 0
    unreported: int = 0
    limited: int = 0
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class RequestsReport:
    """Model requests to the caller's endpoints (the team's, for its admins)."""

    from_: datetime = field(default=_EPOCH, metadata={"json": "from"})
    to: datetime = _EPOCH
    items: tuple[RequestsRow, ...] = ()
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


# The activity log (ADR-0031).


@dataclass(frozen=True)
class ActivityEntry:
    """One action through the API, succeeded or refused (``error`` says why)."""

    id: int = 0
    at: datetime = _EPOCH
    request_id: str = ""
    actor: str = ""
    user_id: str = ""
    credential: str = ""
    action: str = ""
    target: str = ""
    detail: str = ""
    status: int = 0
    error: str = ""
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class ActivityPage:
    """A page of the log, newest first; ``next_before`` asks for the older page after it
    (0: none)."""

    items: tuple[ActivityEntry, ...] = ()
    next_before: int = 0
    raw: dict[str, Any] = field(default_factory=dict, repr=False, compare=False)
