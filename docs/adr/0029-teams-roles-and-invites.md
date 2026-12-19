# 0029. Teams, roles, and invites: who's in, and who sees what

- **Status:** Proposed (roadmap Phase 2, step "users, invites, teams": part 2a, teams, roles, and
  invites, is built; limits per person, usage reports, and access that ends with the account are
  [ADR-0030](0030-gpu-limits-and-usage-reports.md))
- **Date:** 2026-11-29
- **Deciders:** Krishnanand
- **Builds on:** ADR-0012 (local accounts), ADR-0014 (trust levels), ADR-0015 (nothing hidden from its
  owner)

> **Phases renumbered 2026-12-20 ([roadmap](../roadmap.md)):** Windows is now Phase 3, so the Datacenter, which this record calls Phase 3, is Phase 5.

## Context

A Lab is shared: a class, a research group, a small company. Until now an instance had one account,
the owner `einsora setup` created. Everyone else would have had to share it. A Lab needs:

- **More people**, added without an email server (Einsora is self-hosted and has none).
- **Isolation between people where it matters.** In a class, students mustn't read each other's
  notebooks, timelines, or output; the teacher must see all of them.
- **Trust that follows the trust matrix.** Students are *invited* users: their workloads need strong
  isolation, never native macOS execution, which is for the machine's owner.

The isolation boundary is already the **tenant** (rule 3, rule 8): its workloads, quotas, machines,
and trust tier (`trusted` for the owner's own team, `untrusted` for invited people).

## Decision

**A team is a tenant.** The dashboard and CLI say *team*; the code keeps *tenant*. A user belongs to
one team. Creating a team picks its trust tier: **invited** (`untrusted`, the default) or
**trusted** (the owner's own people, who may run native workloads on the owner's machines).

**Every account has a role:**

| Role | Who | Can |
|---|---|---|
| **owner** | Whoever runs the instance: the first account (`einsora setup`), in the trusted home team | Everything an admin can, in **every** team; create teams |
| **admin** | A team's organizer: a teacher, a TA, a team lead | See and act on every workload in their team; invite people into it (an invited team); change members' roles; disable and re-enable members |
| **member** | Everyone else | Launch workloads, and see and act on **their own** |

- **Members see only their own workloads.** Their lists, timelines, output, exports, and access
  (including model endpoints through the access proxy, with an API token) are limited to workloads
  they created; another member's workload is a 404, exactly like another team's
  (rule 8). Admins and owners see the whole team. Workloads record their creator's account
  (`workloads.user_id`); one made before this, or by a caller without a local account (dev, OIDC),
  is visible to admins only. Workload views say who launched each one (`created_by`, already in
  its export), so admins can tell their members' work apart.
- **Only admins manage a team's machines.** A machine in a team hosts its members' workloads, and
  whoever runs it can see them, so enrolling, renewing, and revoking machines is for admins and the
  owner. A member could otherwise enroll their own computer and have classmates' workloads placed
  on it. Members see the team's machines, and how many of their own workloads each holds.
- **The owner acts in any team** by naming it: the `X-Einsora-Team` header, `EINSORA_TEAM` for the
  CLI, and the dashboard's team picker. Anyone else naming another team gets a 404. The
  owner holds the instance's keys anyway (tenancy and isolation: the operator); this makes that
  explicit and recorded, instead of a backdoor. Actions in a team are recorded as the owner's in its
  timelines.
- **Dev and OIDC callers are admins** of their team, as before (OIDC roles come with RBAC, Phase 3).

**Invites are links, not emails.** An admin (or the owner, for any team) invites an email address,
with the role *member* or *admin*. Into a **trusted** team only the owner invites: its people run code
natively on its machines, so who joins it is the owner's decision, not a team admin's. The control plane returns a one-time link, shown once, carrying a
random token in its fragment (`/invite#…`, so it never reaches a server log or a `Referer`); the store
keeps only its SHA-256. It expires in seven days. Whoever opens it sets a password (12 or more
characters, as for every account) and is signed in, in that team, with that role; the email is the
one invited, so an invite can't be redeemed for another address. Before choosing a password, the
invited person sees which team, address, and role the link is for (`POST /v1/invites/preview`,
with the token in the body, never a URL). An invite is used once, can be revoked before then, and an
email that already has an account can't be invited. Previewing and accepting are rate-limited like
sign-in.

**Members are managed, never deleted.** Admins (and the owner) list their team's members, change
roles between member and admin, and disable or re-enable accounts. A disabled account can't sign in,
and its sessions and API tokens stop working at once; its workloads keep running until an admin
stops them, and stay in the team's history. A notebook it already had open through the access proxy
ends within about 10 seconds, kernel connections included
([ADR-0030](0030-gpu-limits-and-usage-reports.md)). An admin can't disable or demote themselves, and the
last owner can't be disabled.

**Seeing isn't isolation.** Roles decide who sees and acts on which workloads through the API. They
don't separate workloads at runtime: in one team, workloads that run with weak isolation (natively
on a Mac, or in plain containers) share their machine and aren't protected from each other, and
whoever runs a machine can see what runs on it. Separation between people who don't trust each
other comes from the trust matrix: different teams, and strong isolation for invited ones.

## Consequences

- A class is one team (invited tier), an invite link per student, and TAs as admins. Students see
  only their own work; the teacher sees everyone's. Students get strong isolation by the trust
  matrix, because their team is invited; a trusted team is an explicit choice.
- **What runs where today.** Machines belong to one team and are private to it (sharing with other
  teams is ADR-0014, not built yet), and weak-isolation drivers run only a machine's own team's
  workloads. So:
  - In a **Datacenter**, an invited team runs behind KubeVirt or Kata.
  - On **Solo and Lab**, a new team runs only on machines enrolled into it. An invited team gets
    strong isolation, which on a Mac means VMs, and the VM drivers (`macos-vz`, `libvirt`) are
    later in Phase 2. Until machine sharing and those drivers land, a teacher can't lend their own
    Mac to an invited class. They can add people they trust to their own (trusted) team as
    members: those people see only their own work in Einsora, but run natively beside everyone
    else's.
- A person in two classes needs one account per team, under different email addresses. Membership of
  several teams is future work (Phase 3, with SSO and RBAC).
- A team's quota is shared by its members unless its admins cap each person
  ([ADR-0030](0030-gpu-limits-and-usage-reports.md)). A launch it refuses says how many of the team's
  GPUs are in use (never whose), so the refusal can be understood.
- The activity log (who invited whom, who disabled whom) is the next Phase 2 item; these actions are
  in the operator's request log meanwhile.

## Alternatives considered

- **Everyone in a team sees everything** (like a shared project): simplest, but a class would expose
  students' notebooks and output to each other.
- **One team per student**, grouped for the teacher: as private, but every admin action multiplies by
  the class size, and quotas and reports would need a grouping layer anyway.
- **Membership of several teams, with a team picked per session:** the general model, but it changes
  how sessions, tokens, and every principal resolve their team; kept for when SSO brings it anyway.
- **Invites by email:** needs an SMTP server and its credentials on every instance; a link the admin
  shares works everywhere, as Grafana does without SMTP.
- **An owner who can't see other teams:** the operator can read the database regardless; hiding it
  would only make the access unrecorded.
