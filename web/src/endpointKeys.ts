// Rate limits per endpoint key (ADR-0034). Mirrors domain.MaxKeyRequestsPerMinute.

export const maxRequestsPerMinute = 100_000;

/** How a key's limit reads in a table: "none", or "60 / min". */
export function rateLimitShown(requestsPerMinute: number): string {
  return requestsPerMinute > 0 ? `${requestsPerMinute} / min` : "none";
}

/**
 * Reads a limit typed into a form: blank or 0 is no limit; otherwise a whole number up to the
 * maximum. Returns an error message for anything else.
 */
export function parseRateLimit(text: string): number | { error: string } {
  const t = text.trim();
  if (t === "") return 0;
  if (!/^\d+$/.test(t) || Number(t) > maxRequestsPerMinute) {
    return { error: `A rate limit is a whole number of requests a minute, up to ${maxRequestsPerMinute} (0 or blank: none).` };
  }
  return Number(t);
}
