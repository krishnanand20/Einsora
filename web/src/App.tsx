import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect } from "react";
import { Navigate, NavLink, Route, Routes, useLocation, useNavigate } from "react-router";

import { api, ApiError } from "./api/client";
import { ActivityPage } from "./pages/ActivityPage";
import { AgentEnrollmentsPage } from "./pages/AgentEnrollmentsPage";
import { InvitePage } from "./pages/InvitePage";
import { LaunchPage } from "./pages/LaunchPage";
import { LoginPage } from "./pages/LoginPage";
import { MachinesPage } from "./pages/MachinesPage";
import { TeamPage } from "./pages/TeamPage";
import { TeamsPage } from "./pages/TeamsPage";
import { TokensPage } from "./pages/TokensPage";
import { UsagePage } from "./pages/UsagePage";
import { WorkloadDetailPage } from "./pages/WorkloadDetailPage";
import { WorkloadsPage } from "./pages/WorkloadsPage";
import { useSwitchTeam } from "./switchTeam";
import { currentTeam, seesTeam, setCurrentTeam } from "./teams";

/** Pages for someone who isn't signed in: signing in, and joining a team from an invite link. */
const publicPages: Record<string, () => React.JSX.Element> = { "/login": LoginPage, "/invite": InvitePage };

export function App() {
  const location = useLocation();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const switchTeam = useSwitchTeam();
  const publicPage = publicPages[location.pathname];
  const me = useQuery({ queryKey: ["me"], queryFn: api.me, retry: false, enabled: !publicPage });
  const owner = me.data?.role === "owner";
  const teams = useQuery({ queryKey: ["teams"], queryFn: api.listTeams, enabled: owner });
  const logout = useMutation({
    mutationFn: api.logout,
    onSettled: () => {
      setCurrentTeam(null); // the next person to sign in here acts in their own team
      queryClient.clear();
      navigate("/login");
    },
  });

  // A team picked earlier that no longer resolves for this account: go back to your own.
  const lostTeam = me.error instanceof ApiError && me.error.status === 404 && currentTeam() !== null;
  useEffect(() => {
    if (lostTeam) void switchTeam(null);
  }, [lostTeam, switchTeam]);

  const signedOut = me.error instanceof ApiError && me.error.status === 401;
  if (publicPage) {
    const Page = publicPage;
    return (
      <div className="shell">
        <header className="topbar">
          <span className="brand">Einsora</span>
        </header>
        <main>
          <Page />
        </main>
      </div>
    );
  }
  if (signedOut) {
    return <Navigate to={`/login?next=${encodeURIComponent(location.pathname + location.search)}`} replace />;
  }
  const local = me.data?.auth_mode === "local";

  return (
    <div className="shell">
      <header className="topbar">
        <span className="brand">Einsora</span>
        <nav>
          <NavLink to="/" end>
            Workloads
          </NavLink>
          <NavLink to="/launch">Launch</NavLink>
          <NavLink to="/machines">Machines</NavLink>
          <NavLink to="/usage">Usage</NavLink>
          <NavLink to="/activity">Activity</NavLink>
          {local && seesTeam(me.data?.role) && <NavLink to="/team">Team</NavLink>}
          {local && owner && <NavLink to="/teams">Teams</NavLink>}
          {local && <NavLink to="/tokens">API tokens</NavLink>}
        </nav>
        {me.data && (
          <span className="who muted">
            {me.data.email ?? me.data.subject} ·{" "}
            {owner && teams.data ? (
              <select
                aria-label="Team you're acting in"
                value={me.data.tenant}
                onChange={(e) => void switchTeam(e.target.value)}
              >
                {teams.data.items.map((t) => (
                  <option key={t.slug} value={t.slug}>
                    {t.name}
                  </option>
                ))}
              </select>
            ) : (
              me.data.tenant
            )}
            {local && (
              <button className="link" onClick={() => logout.mutate()} disabled={logout.isPending}>
                Sign out
              </button>
            )}
          </span>
        )}
      </header>
      <main>
        <Routes>
          <Route path="/" element={<WorkloadsPage />} />
          <Route path="/launch" element={<LaunchPage />} />
          <Route path="/workloads/:id" element={<WorkloadDetailPage />} />
          <Route path="/machines" element={<MachinesPage />} />
          <Route path="/machines/enroll" element={<AgentEnrollmentsPage key={location.search} />} />
          <Route path="/team" element={<TeamPage />} />
          <Route path="/teams" element={<TeamsPage />} />
          <Route path="/tokens" element={<TokensPage />} />
          <Route path="/usage" element={<UsagePage />} />
          <Route path="/activity" element={<ActivityPage />} />
        </Routes>
      </main>
    </div>
  );
}
