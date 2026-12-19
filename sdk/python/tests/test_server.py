"""The SDK against the real server: `einsora dev`, built from this checkout (conftest.py).

Every object the server returns goes through known(), so a field the API adds fails here until the
SDK has it too (ADR-0042).
"""

from __future__ import annotations

import dataclasses
import os
import stat
import uuid
from collections.abc import Callable, Iterator
from dataclasses import dataclass
from datetime import timedelta
from pathlib import Path

import httpx
import pytest

import einsora
from conftest import Server, known
from einsora import Einsora


def name() -> str:
    return "sdk-" + uuid.uuid4().hex[:8]


def launch_notebook(client: Einsora, **extra: object) -> einsora.types.Workload:
    w = client.workloads.launch(
        name=str(extra.pop("name", name())),
        kind="notebook",
        image_id="pytorch-notebook",
        gpu_class=str(extra.pop("gpu_class", "l40s-48gb")),
        **extra,  # type: ignore[arg-type]
    )
    return known(w)


def test_who_and_what(owner: Einsora) -> None:
    me = known(owner.me())
    assert (me.email, me.role, me.tenant, me.auth_mode) == (
        "owner@example.com",
        "owner",
        "home",
        "local",
    )
    cat = known(owner.catalog())
    assert cat.regions[0].id == "local"
    assert "l40s-48gb" in {c.id for c in cat.gpu_classes}
    assert {i.kind for i in cat.images} >= {"notebook", "endpoint"}


def test_a_notebooks_life(owner: Einsora, tmp_path: Path) -> None:
    w = launch_notebook(owner)
    assert w.state == "pending"
    assert w.created_by == "owner@example.com"
    w = known(owner.workloads.wait(w, timeout=30, poll_interval=0.1))
    assert (w.state, w.placed_class, w.region) == ("running", "l40s-48gb", "local")
    assert known(owner.workloads.find(w.name)).id == w.id
    assert w.id in {x.id for x in known(owner.workloads.list())}

    events = known(owner.workloads.events(w))
    assert [e.to for e in events][:1] == ["pending"]
    assert events[-1].to == "running"
    assert all(e.reason for e in events), "every decision has its reason"

    page = known(owner.workloads.logs(w))
    assert not page.collected and page.notes, (
        "the fake runtime's output isn't collected, and says so"
    )
    stream = owner.workloads.stream_logs(w)
    assert list(stream) == [] and stream.notes == list(page.notes)

    export = owner.workloads.export(w)
    assert export.filename == f"einsora-{w.name}-{w.id}.json"
    saved = export.save(tmp_path)
    assert saved.read_bytes() == export.body
    assert stat.S_IMODE(os.stat(saved).st_mode) == 0o600
    with pytest.raises(FileExistsError):
        export.save(tmp_path)

    with pytest.raises(einsora.BadRequestError) as access:
        owner.workloads.access(w)  # the access proxy runs only with agents
    assert access.value.code == "invalid_request" and access.value.request_id

    w = known(owner.workloads.stop(w))
    assert owner.workloads.wait(w, "stopped", timeout=30, poll_interval=0.1).state == "stopped"
    owner.workloads.start(w)
    owner.workloads.wait(w, timeout=30, poll_interval=0.1)
    owner.workloads.delete(w)
    assert (
        known(owner.workloads.wait(w, "deleted", timeout=30, poll_interval=0.1)).state == "deleted"
    )
    assert w.id not in {x.id for x in owner.workloads.list()}
    assert w.id in {x.id for x in owner.workloads.list(include_deleted=True)}
    with pytest.raises(einsora.WorkloadFailedError) as failed:
        owner.workloads.wait(w, timeout=30, poll_interval=0.1)
    assert failed.value.workload.state == "deleted" and failed.value.reason


class LoseFirstLaunchAnswer(httpx.BaseTransport):
    """Sends requests to the server, but loses the answer to the first launch, as a dropped
    connection would, after the server has done it."""

    def __init__(self) -> None:
        self.inner = httpx.HTTPTransport()
        self.launches: list[str] = []

    def handle_request(self, request: httpx.Request) -> httpx.Response:
        resp = self.inner.handle_request(request)
        if request.method == "POST" and request.url.path == "/v1/workloads":
            self.launches.append(request.headers["Idempotency-Key"])
            if len(self.launches) == 1:
                resp.read()
                resp.close()
                raise httpx.ReadError("the connection was lost", request=request)
        return resp


def test_a_launch_sent_again_runs_once(server: Server, owner: Einsora) -> None:
    transport = LoseFirstLaunchAnswer()
    token = owner._token
    with Einsora(
        server.url, token=token, environ={}, http_client=httpx.Client(transport=transport)
    ) as c:
        c._sleep = lambda _: None
        w = launch_notebook(c)
    assert len(transport.launches) == 2 and transport.launches[0] == transport.launches[1]
    assert [x.id for x in owner.workloads.list() if x.name == w.name] == [w.id]
    owner.workloads.delete(w)


def test_an_endpoint_its_replicas_and_keys(owner: Einsora) -> None:
    ep = known(
        owner.workloads.launch(
            name=name(),
            kind="endpoint",
            image_id="openai-endpoint",
            gpu_class="l40s-48gb",
            model_uri="hf://org/model",
            replicas=2,
            fallback=["a100-80gb"],
            fallback_after=timedelta(minutes=5),
        )
    )
    assert (ep.replicas, ep.fallback, ep.fallback_after) == (2, ("a100-80gb",), "5m0s")
    owner.workloads.wait(ep, timeout=30, poll_interval=0.1)
    replicas = [w for w in owner.workloads.list() if w.replica_of == ep.id]
    assert len(replicas) == 1 and replicas[0].replica == 2
    with pytest.raises(einsora.BadRequestError) as refused:
        owner.workloads.stop(replicas[0])  # a replica is managed through its endpoint
    assert ep.id in refused.value.message
    assert known(owner.workloads.scale(ep, 1)).replicas == 1
    with pytest.raises(einsora.APIError):
        owner.workloads.move_back(ep)  # it isn't on a fallback

    key = known(owner.keys.create(ep, "app", requests_per_minute=60))
    assert key.key.startswith("tek_") and key.requests_per_minute == 60
    assert key.expires_at is not None and key.key not in repr(key)
    owner.keys.set_limit(ep, key, 120)
    (listed,) = known(owner.keys.list(ep))
    assert (listed.id, listed.requests_per_minute, listed.key) == (key.id, 120, "")
    owner.keys.revoke(ep, key)
    assert owner.keys.list(ep)[0].revoked_at is not None
    owner.workloads.delete(ep)


@dataclass
class Side:
    """An endpoint, one of its keys, and the client of the person who made them."""

    client: Einsora
    endpoint: einsora.types.Workload
    key: einsora.types.EndpointKey

    def snapshot(self) -> tuple[object, ...]:
        """What a call from outside must leave as it was."""
        w = self.client.workloads.get(self.endpoint)
        keys = self.client.keys.list(self.endpoint)
        return (w.state, w.replicas, [(k.id, k.requests_per_minute, k.revoked_at) for k in keys])


@dataclass
class People:
    """Two teams: home (the owner, its admin, and dan, a member) and acme (carol, its admin)."""

    owner: Einsora
    dan: Einsora
    dan_member: einsora.types.Member
    carol: Einsora
    home: Side
    acme: Side


def make_side(client: Einsora) -> Side:
    ep = client.workloads.launch(
        name=name(),
        kind="endpoint",
        image_id="openai-endpoint",
        gpu_class="l40s-48gb",
        model_uri="hf://org/model",
    )
    ep = client.workloads.wait(ep, timeout=30, poll_interval=0.1)
    return Side(client, ep, client.keys.create(ep, "app", requests_per_minute=60))


@pytest.fixture(scope="module")
def people(server: Server, owner: Einsora) -> Iterator[People]:
    with Einsora(server.url, token=owner._token, team="acme", environ={}) as as_acme:
        carol = server.accept(as_acme.invites.create("carol@example.com", role="admin").token)
    dan = server.accept(owner.invites.create("dan@example.com").token)
    assert (carol.me().tenant, carol.me().role) == ("acme", "admin")
    assert (dan.me().tenant, dan.me().role) == ("home", "member")
    (dan_member,) = [m for m in owner.members.list() if m.email == "dan@example.com"]
    p = People(owner, dan, dan_member, carol, make_side(owner), make_side(carol))
    yield p
    for side in (p.home, p.acme):
        side.client.workloads.delete(side.endpoint)
    carol.close()
    dan.close()


# Every call on a workload, by someone who mustn't see it: each must answer 404, as if the
# workload weren't there (rule 8), and change nothing.
WORKLOAD_CALLS: dict[str, Callable[[Einsora, Side], object]] = {
    "get": lambda c, s: c.workloads.get(s.endpoint),
    "events": lambda c, s: c.workloads.events(s.endpoint),
    "logs": lambda c, s: c.workloads.logs(s.endpoint),
    "stream_logs": lambda c, s: list(c.workloads.stream_logs(s.endpoint, follow=False)),
    "export": lambda c, s: c.workloads.export(s.endpoint),
    "access": lambda c, s: c.workloads.access(s.endpoint),
    "stop": lambda c, s: c.workloads.stop(s.endpoint),
    "start": lambda c, s: c.workloads.start(s.endpoint),
    "scale": lambda c, s: c.workloads.scale(s.endpoint, 3),
    "move_back": lambda c, s: c.workloads.move_back(s.endpoint),
    "delete": lambda c, s: c.workloads.delete(s.endpoint),
    "keys.list": lambda c, s: c.keys.list(s.endpoint),
    "keys.create": lambda c, s: c.keys.create(s.endpoint, "stolen"),
    "keys.set_limit": lambda c, s: c.keys.set_limit(s.endpoint, s.key, 1),
    "keys.revoke": lambda c, s: c.keys.revoke(s.endpoint, s.key),
}

# Who tries, and whose endpoint: another team's, each way, and a teammate's, as a member.
OUTSIDERS: dict[str, Callable[[People], tuple[Einsora, Side]]] = {
    "home's owner, acme's endpoint": lambda p: (p.owner, p.acme),
    "acme's admin, home's endpoint": lambda p: (p.carol, p.home),
    "home's member, the owner's endpoint": lambda p: (p.dan, p.home),
}


@pytest.mark.parametrize("call", WORKLOAD_CALLS)
@pytest.mark.parametrize("who", OUTSIDERS)
def test_a_workload_is_not_found_by_those_who_mustnt_see_it(
    people: People, who: str, call: str
) -> None:
    client, side = OUTSIDERS[who](people)
    before = side.snapshot()
    answer = refusal(client, side, call)
    ghost = Side(
        side.client,
        dataclasses.replace(side.endpoint, id=str(uuid.uuid4())),
        dataclasses.replace(side.key, id=str(uuid.uuid4())),
    )
    assert answer == refusal(client, ghost, call), "the answer mustn't say the workload exists"
    # einsora dev has no access proxy, so it refuses to open every workload, before looking.
    assert answer[0] is (einsora.BadRequestError if call == "access" else einsora.NotFoundError)
    assert side.snapshot() == before


def refusal(client: Einsora, side: Side, call: str) -> tuple[object, ...]:
    with pytest.raises(einsora.APIError) as e:
        WORKLOAD_CALLS[call](client, side)
    return type(e.value), e.value.status, e.value.code, e.value.message


@pytest.mark.parametrize("who", OUTSIDERS)
def test_a_workload_isnt_listed_for_those_who_mustnt_see_it(people: People, who: str) -> None:
    client, side = OUTSIDERS[who](people)
    assert side.endpoint.id not in {w.id for w in client.workloads.list(include_deleted=True)}
    with pytest.raises(einsora.EinsoraError, match="no workload named"):
        client.workloads.find(side.endpoint.name)


def test_another_teams_people_and_invites_are_not_found(people: People) -> None:
    owner, carol, dan = people.owner, people.carol, people.dan_member
    invite = owner.invites.create("eve@example.com")
    with pytest.raises(einsora.NotFoundError):
        carol.invites.revoke(invite)
    assert [i.revoked_at for i in owner.invites.list() if i.id == invite.id] == [None]

    with pytest.raises(einsora.NotFoundError):
        carol.members.change(dan, role="admin")
    with pytest.raises(einsora.NotFoundError):
        carol.members.change(dan, disabled=True)
    with pytest.raises(einsora.NotFoundError):
        carol.members.set_limit(dan, "l40s-48gb", 1)
    (after,) = [m for m in owner.members.list() if m.id == dan.id]
    assert (after.role, after.disabled_at) == ("member", None)
    assert "dan@example.com" not in {a.email for a in owner.quotas.get().accounts}
    assert "dan@example.com" not in {m.email for m in carol.members.list()}
    owner.invites.revoke(invite)


def test_the_activity_log_stays_in_its_team(people: People) -> None:
    people.dan.workloads.list()  # dan has activity in home
    # A filter names someone in the reader's own team: another team's member has nothing there.
    assert people.carol.activity.list(user=people.dan_member).items == ()
    # A member reads only their own entries, whoever they name.
    (owner_member,) = [m for m in people.owner.members.list() if m.email == "owner@example.com"]
    entries = people.dan.activity.list(user=owner_member).items
    assert entries and {e.user_id for e in entries} == {people.dan_member.id}


def test_teams_members_and_invites(server: Server, owner: Einsora) -> None:
    team = known(owner.teams.create("sdk-" + uuid.uuid4().hex[:6], name="SDK test", gpus=2))
    assert team.tier == "untrusted" and team.slug in {t.slug for t in known(owner.teams.list())}

    invite = known(owner.invites.create("ada@example.com"))
    assert invite.role == "member" and invite.token and invite.token not in repr(invite)
    assert owner.invite_link(invite.token).endswith("/invite#" + invite.token)
    assert known(owner.invites.list())[0].token == ""  # shown only once
    ada = server.accept(invite.token)
    assert (ada.me().email, ada.me().role) == ("ada@example.com", "member")

    mine = launch_notebook(owner)
    theirs = launch_notebook(ada)
    with pytest.raises(einsora.NotFoundError):
        ada.workloads.get(mine)  # a member sees only their own
    assert theirs.id in {w.id for w in owner.workloads.list()}  # the team's admins see all
    with pytest.raises(einsora.PermissionDeniedError):
        ada.members.list()

    (member,) = [m for m in known(owner.members.list()) if m.email == "ada@example.com"]
    assert known(owner.members.change(member, role="admin")).role == "admin"
    assert owner.members.change(member, role="member").role == "member"
    owner.members.set_limit(member, "l40s-48gb", 1)
    quotas = known(owner.quotas.get())
    assert [(a.email, a.max_gpus) for a in quotas.accounts] == [("ada@example.com", 1)]
    owner.members.set_limit(member, "l40s-48gb", None)
    assert owner.quotas.get().accounts == ()

    owner.quotas.set("l40s-48gb", per_person_max_gpus=3)
    (l40s,) = [q for q in owner.quotas.get().items if q.gpu_class == "l40s-48gb"]
    assert l40s.per_person_max_gpus == 3 and l40s.you is not None
    owner.quotas.set("l40s-48gb", max_gpus=64)  # the cap per person is left as it was
    (l40s,) = [q for q in owner.quotas.get().items if q.gpu_class == "l40s-48gb"]
    assert (l40s.team.max_gpus, l40s.per_person_max_gpus) == (64, 3)
    owner.quotas.set("l40s-48gb", per_person_max_gpus=None)

    other = owner.invites.create("bob@example.com", role="admin")
    owner.invites.revoke(other)
    assert [i.revoked_at is not None for i in owner.invites.list() if i.id == other.id] == [True]

    disabled = owner.members.change(member, disabled=True)
    assert disabled.disabled_at is not None
    with pytest.raises(einsora.AuthenticationError):
        ada.me()  # a disabled account's tokens stop working at once
    for w in (mine, theirs):
        owner.workloads.delete(w)


def test_usage_and_activity(owner: Einsora) -> None:
    report = known(owner.usage.report())
    assert report.from_ < report.to
    known(owner.usage.teams("2026-01-01", "2026-12-31"))
    known(owner.usage.requests())

    page = known(owner.activity.list(limit=2))
    assert len(page.items) == 2 and page.next_before
    entries = list(owner.activity.entries())
    assert [e.id for e in entries] == sorted((e.id for e in entries), reverse=True)
    assert "token.create" in {e.action for e in entries}
    export = owner.activity.export()
    assert export.filename.startswith("einsora-activity-home-") and export.body.startswith(b"{")


def test_errors_say_what_and_where(server: Server, owner: Einsora) -> None:
    with pytest.raises(einsora.AuthenticationError) as e:
        Einsora(server.url, token="tsk_" + "x" * 40, environ={}).me()
    assert e.value.status == 401 and e.value.request_id
    with pytest.raises(einsora.BadRequestError) as bad:
        launch_notebook(owner, gpu_class="no-such-class")
    assert bad.value.code == "invalid_request" and "no-such-class" in bad.value.message
    with pytest.raises(einsora.NotFoundError):
        owner.machines.get(str(uuid.uuid4()))
    assert known(owner.machines.list()) == ()
