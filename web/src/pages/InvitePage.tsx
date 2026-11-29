import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, useState } from "react";
import { useNavigate } from "react-router";

import { api } from "../api/client";
import { setCurrentTeam, tokenFromHash } from "../teams";

/** Reads the token from the link's fragment once, then removes it from the address bar and history. */
function useInviteToken(): string | null {
  const [token] = useState(() => {
    const t = tokenFromHash(window.location.hash);
    if (window.location.hash) window.history.replaceState(null, "", window.location.pathname);
    return t;
  });
  return token;
}

/**
 * Joining a team from an invite link (ADR-0029): the page says which team, address, and role the
 * link is for, and the invited person picks their password. Then they're signed in.
 */
export function InvitePage() {
  const token = useInviteToken();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const [mismatch, setMismatch] = useState(false);
  const preview = useQuery({
    queryKey: ["invite-preview"],
    queryFn: () => api.previewInvite(token ?? ""),
    enabled: token !== null,
    retry: false,
    staleTime: Infinity,
  });
  const accept = useMutation({
    mutationFn: (password: string) => api.acceptInvite(token ?? "", password),
    onSuccess: async () => {
      setCurrentTeam(null); // a new account acts in its own team
      // Drop anything cached for whoever used this browser before; the used invite needs no refetch.
      await queryClient.resetQueries({ predicate: (q) => q.queryKey[0] !== "invite-preview" });
      navigate("/", { replace: true });
    },
  });

  function onSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const f = new FormData(e.currentTarget);
    const password = String(f.get("password"));
    setMismatch(password !== String(f.get("confirm")));
    if (password === String(f.get("confirm"))) accept.mutate(password);
  }

  if (token === null) {
    return (
      <section className="narrow">
        <h1>Join a team</h1>
        <p className="error">
          This page needs the whole invite link, including the part after <code>#</code>. Open the link you were sent
          again, or ask for a new one.
        </p>
      </section>
    );
  }
  if (preview.isPending) return <p>Checking your invite…</p>;
  if (preview.isError) {
    return (
      <section className="narrow">
        <h1>Join a team</h1>
        <p className="error">{preview.error.message}</p>
      </section>
    );
  }

  const pv = preview.data;
  return (
    <section className="narrow">
      <h1>Join {pv.team.name}</h1>
      <p>
        You're invited as <strong>{pv.role}</strong>. Your account will be <strong>{pv.email}</strong>. The invite
        works once, until {new Date(pv.expires_at).toLocaleString()}.
      </p>
      <p className="muted">
        {pv.role === "member"
          ? "Members see and manage their own workloads. The team's admins, and the people who run the machines, can see them too."
          : "Admins see and manage every workload in the team, and invite and manage its members."}
      </p>
      <form className="form" onSubmit={onSubmit}>
        <input type="hidden" name="username" autoComplete="username" value={pv.email} />
        <label>
          Choose a password
          <input name="password" type="password" autoComplete="new-password" minLength={12} required autoFocus />
        </label>
        <label>
          Type it again
          <input name="confirm" type="password" autoComplete="new-password" minLength={12} required />
        </label>
        {mismatch && <p className="error">The passwords don't match.</p>}
        {accept.isError && <p className="error">{accept.error.message}</p>}
        <button type="submit" disabled={accept.isPending}>
          {accept.isPending ? "Joining…" : `Join ${pv.team.name}`}
        </button>
      </form>
    </section>
  );
}
