import { useQueryClient } from "@tanstack/react-query";
import { useCallback } from "react";
import { useNavigate } from "react-router";

import { setCurrentTeam } from "./teams";

/**
 * Switches the team the owner acts in (ADR-0029). Every cached query is reset first, so one team's
 * data is never shown while acting in another; null goes back to the owner's own team.
 */
export function useSwitchTeam(): (slug: string | null) => Promise<void> {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  return useCallback(
    async (slug: string | null) => {
      setCurrentTeam(slug);
      await queryClient.resetQueries();
      navigate("/");
    },
    [queryClient, navigate],
  );
}
