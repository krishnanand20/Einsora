// Usage reports and limits as shown (ADR-0030): hours of what ran, never money.

/** Seconds as hours, to two decimals. */
export function hours(seconds: number): string {
  return (seconds / 3600).toFixed(2);
}

export type PeriodName = "this-month" | "last-month" | "last-30-days";

export interface Period {
  /** Dates, YYYY-MM-DD, UTC, both included. */
  from: string;
  to: string;
}

const day = (d: Date) => d.toISOString().slice(0, 10);

/** A named period as of now, in UTC, as the API counts it. */
export function period(name: PeriodName, now: Date): Period {
  const y = now.getUTCFullYear();
  const m = now.getUTCMonth();
  switch (name) {
    case "this-month":
      return { from: day(new Date(Date.UTC(y, m, 1))), to: day(now) };
    case "last-month":
      return { from: day(new Date(Date.UTC(y, m - 1, 1))), to: day(new Date(Date.UTC(y, m, 0))) };
    case "last-30-days":
      return { from: day(new Date(now.getTime() - 29 * 86400_000)), to: day(now) };
  }
}

/** Sums of seconds and GPU-seconds over rows. */
export function totals(rows: { seconds: number; gpu_seconds: number }[]): { seconds: number; gpu_seconds: number } {
  return rows.reduce((t, r) => ({ seconds: t.seconds + r.seconds, gpu_seconds: t.gpu_seconds + r.gpu_seconds }), {
    seconds: 0,
    gpu_seconds: 0,
  });
}

/** A limit as people read it: a number, or "none" for no cap. */
export function limitShown(max: number | null | undefined): string {
  return max === null || max === undefined ? "none" : String(max);
}

/** A typed limit: a whole number of GPUs, or empty for none (null). undefined: not a limit. */
export function parseLimit(text: string): number | null | undefined {
  const t = text.trim();
  if (t === "" || t.toLowerCase() === "none") return null;
  return /^\d{1,5}$/.test(t) ? Number(t) : undefined;
}
