import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, useState } from "react";

import { api } from "../api/client";
import type { CreatedInvite, Member, MemberChange, Role } from "../api/types";
import { assignableRoles, canInvite, inviteLink, inviteStatus } from "../teams";
import { TeamLimits } from "./TeamLimits";

function when(at?: string) {
  return at ? new Date(at).toLocaleString() : "—";
}

/**
 * A team's members and invites, for its admins (ADR-0029). An invite is a link that makes one
 * account, once, within 7 days; Einsora sends no email, so the admin sends the link themselves.
 */
export function TeamPage() {
  const queryClient = useQueryClient();
  const me = useQuery({ queryKey: ["me"], queryFn: api.me });
  const teams = useQuery({ queryKey: ["teams"], queryFn: api.listTeams });
  const members = useQuery({ queryKey: ["members"], queryFn: api.listMembers });
  const invites = useQuery({ queryKey: ["invites"], queryFn: api.listInvites });
  const [created, setCreated] = useState<CreatedInvite | null>(null);
  const [copied, setCopied] = useState(false);

  const invite = useMutation({
    mutationFn: ({ email, role }: { email: string; role: Role }) => api.createInvite(email, role),
    onSuccess: (inv) => {
      setCreated(inv);
      setCopied(false);
      void queryClient.invalidateQueries({ queryKey: ["invites"] });
    },
  });
  const revoke = useMutation({
    mutationFn: api.revokeInvite,
    onSettled: () => queryClient.invalidateQueries({ queryKey: ["invites"] }),
  });
  const change = useMutation({
    mutationFn: ({ id, ch }: { id: string; ch: MemberChange }) => api.changeMember(id, ch),
    onSettled: () => queryClient.invalidateQueries({ queryKey: ["members"] }),
  });

  const team = teams.data?.items.find((t) => t.slug === me.data?.tenant);
  const roles = me.data ? assignableRoles(me.data.role, team) : [];
  const mayInvite = me.data ? canInvite(me.data.role, team) : false;
  const link = created ? inviteLink(window.location.origin, created.token) : "";

  function onInvite(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const f = new FormData(e.currentTarget);
    invite.mutate({ email: String(f.get("email")).trim(), role: String(f.get("role")) as Role });
    e.currentTarget.reset();
  }

  function isMe(m: Member) {
    return m.email === me.data?.email;
  }

  if (members.isError) return <p className="error">{members.error.message}</p>;

  return (
    <section>
      <h1>{team ? team.name : "Team"}</h1>
      <p className="muted">
        {team?.tier === "trusted"
          ? "A trusted team: its people may run workloads natively on the team's machines."
          : "An invited team: its workloads get strong isolation."}{" "}
        Members see their own workloads; admins see every workload in the team. That's who sees what, not isolation:
        workloads that run natively on one machine aren't isolated from each other, and whoever runs a machine can see
        what runs on it.
      </p>

      <h2>Invite someone</h2>
      {!mayInvite && team?.tier === "trusted" && (
        <p className="muted">
          Only the instance's owner invites people into a trusted team, because its people run code natively on its
          machines.
        </p>
      )}
      {created && (
        <div className="notice">
          <p>
            <strong>Send this link to {created.email} privately.</strong> It makes their account once, until{" "}
            {when(created.expires_at)}, and won't be shown again. Einsora sends no email.
          </p>
          <code className="secret">{link}</code>
          <p>
            <button
              onClick={() => {
                void navigator.clipboard?.writeText(link).then(() => setCopied(true));
              }}
            >
              {copied ? "Copied" : "Copy link"}
            </button>{" "}
            <button onClick={() => setCreated(null)}>Done</button>
          </p>
        </div>
      )}
      {mayInvite && (
        <form className="form" onSubmit={onInvite}>
          <div className="row">
            <label>
              Email
              <input name="email" type="email" required placeholder="student@example.com" />
            </label>
            <label>
              Role
              <select name="role" defaultValue="member">
                <option value="member">member: their own workloads</option>
                <option value="admin">admin: the whole team</option>
              </select>
            </label>
          </div>
          {invite.isError && <p className="error">{invite.error.message}</p>}
          <button type="submit" disabled={invite.isPending}>
            Create invite link
          </button>
        </form>
      )}

      <h2>Invites</h2>
      {invites.isError && <p className="error">{invites.error.message}</p>}
      {revoke.isError && <p className="error">{revoke.error.message}</p>}
      {(invites.data?.items ?? []).length === 0 ? (
        <p className="muted">No invites yet.</p>
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>Email</th>
                <th>Role</th>
                <th>Status</th>
                <th>Created</th>
                <th>Expires</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {(invites.data?.items ?? []).map((inv) => {
                const status = inviteStatus(inv, new Date());
                return (
                  <tr key={inv.id}>
                    <td>{inv.email}</td>
                    <td>{inv.role}</td>
                    <td>{status}</td>
                    <td>{when(inv.created_at)}</td>
                    <td>{when(inv.expires_at)}</td>
                    <td className="actions">
                      {status === "open" && (
                        <button className="danger" disabled={revoke.isPending} onClick={() => revoke.mutate(inv.id)}>
                          revoke
                        </button>
                      )}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}

      <h2>Members</h2>
      {change.isError && <p className="error">{change.error.message}</p>}
      <div className="table-wrap">
        <table>
          <thead>
            <tr>
              <th>Email</th>
              <th>Role</th>
              <th>Status</th>
              <th>Joined</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {(members.data?.items ?? []).map((m) => (
              <tr key={m.id}>
                <td>
                  {m.email}
                  {isMe(m) && <span className="muted"> (you)</span>}
                </td>
                <td>
                  {isMe(m) || !roles.includes(m.role) ? (
                    m.role
                  ) : (
                    <select
                      aria-label={`Role of ${m.email}`}
                      value={m.role}
                      disabled={change.isPending}
                      onChange={(e) => change.mutate({ id: m.id, ch: { role: e.target.value as Role } })}
                    >
                      {roles.map((r) => (
                        <option key={r} value={r}>
                          {r}
                        </option>
                      ))}
                    </select>
                  )}
                </td>
                <td>{m.disabled_at ? `disabled ${when(m.disabled_at)}` : "active"}</td>
                <td>{when(m.created_at)}</td>
                <td className="actions">
                  {!isMe(m) &&
                    (m.disabled_at ? (
                      <button disabled={change.isPending} onClick={() => change.mutate({ id: m.id, ch: { disabled: false } })}>
                        enable
                      </button>
                    ) : (
                      <button
                        className="danger"
                        disabled={change.isPending}
                        title="Signs them out and stops their API tokens; their workloads keep running"
                        onClick={() => change.mutate({ id: m.id, ch: { disabled: true } })}
                      >
                        disable
                      </button>
                    ))}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      {me.data && <TeamLimits role={me.data.role} members={members.data?.items ?? []} />}
    </section>
  );
}
