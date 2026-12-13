// GET /api/status, as internal/status.Snapshot writes it. Times are RFC 3339 strings.

export type Snapshot = {
  at: string;
  deployment: string;
  dispatcher: {
    config_enabled: boolean;
    switch: boolean;
    switch_known: boolean;
    switch_at: string | null;
    switch_by: string;
    switch_reason: string;
    hold: { at: string; by: string; reason: string } | null;
    on: boolean;
  };
  leader: { name: string; holder: string | null; fence: number; lease_until: string | null; held: boolean };
  providers: Provider[];
  machine: { sessions: number; max_sessions: number };
  lanes: Lane[];
  claims: Claim[];
  sessions: Session[];
  outbox: {
    pending: number;
    inflight: number;
    held: number;
    dead: number;
    failed: { id: number; kind: string; order_key: string; attempts: number; error: string | null; created_at: string }[];
  };
  mirror: { repo: string; polled_at: string; fresh: boolean; streams: { name: string; updated_at: string }[] }[];
  runners: { name: string; at: string }[];
  events: { at: string; actor: string; action: string; repo: string | null; issue: number | null }[];
};

export type Provider = {
  name: string;
  configured: boolean;
  routine: number | null;
  urgent: number | null;
  windows: { name: string; required: boolean; used_percent: number; resets_at: string | null; measured_at: string; read_at: string }[];
  known: boolean;
  routine_ok: boolean;
  urgent_ok: boolean;
  why: string;
  login: { health: "unknown" | "ok" | "expiring" | "failed"; reason: string; expires_at: string | null; checked_at: string | null } | null;
};

export type Lane = {
  repo: string;
  places: { provider: string; workers: number; workers_max: number; reviewers: number; reviewers_max: number }[];
  queue: { issue: number; title: string; urgent: boolean; wait: string }[];
  working: { issue: number; title: string; agent: string; model: string | null; opened_at: string; pull: number | null; paused: boolean }[];
  review: Pull[];
  ready: Pull[];
  landed: { pull: number; title: string; merged_at: string }[];
};

export type Pull = {
  issue: number;
  title: string;
  pull: number | null;
  round: number;
  max_rounds: number;
  reviewer: string | null;
  model: string | null;
  open_findings: number;
  checks: string;
  conflict: boolean;
};

export type Claim = {
  repo: string;
  issue: number;
  title: string | null;
  agent: string;
  state: "working" | "review";
  fence: number;
  opened_at: string;
  last_activity_at: string;
  lease_until: string | null;
  session_id: string | null;
  tokens: number | null;
  pull: number | null;
  conflict_since: string | null;
  checks_red_since: string | null;
  fixing: "changes" | "conflict" | "checks" | null;
  handoff: string | null;
  waiting: "unstarted" | "unpushed" | "unanswered" | null;
  skipped: "conflict" | "findings" | "checks" | null;
  held: string | null;
};

export type Session = {
  id: string;
  agent: string;
  provider: string;
  model: string | null;
  repo: string | null;
  issue: number | null;
  state: "starting" | "running" | "ended" | "failed" | "dead";
  activity: "busy" | "idle" | "waiting" | null;
  activity_at: string | null;
  started_at: string;
  last_seen_at: string | null;
  gone_at: string | null;
  ended_at: string | null;
  end_reason: string | null;
};

export async function fetchStatus(): Promise<Snapshot> {
  const res = await fetch("/api/status", { headers: { Accept: "application/json" } });
  if (!res.ok) throw new Error(`the coordinator answered ${res.status}`);
  return res.json();
}

/** Ages and distances in words, from the database's clock (`at`), not the browser's. */
export function since(t: string | null, now: string): string {
  if (!t) return "never";
  return span(Date.parse(now) - Date.parse(t)) + " ago";
}

export function until(t: string | null, now: string): string {
  if (!t) return "none";
  const ms = Date.parse(t) - Date.parse(now);
  return ms < 0 ? span(-ms) + " ago" : "in " + span(ms);
}

function span(ms: number): string {
  const s = Math.max(0, Math.round(ms / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.round(s / 60);
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  if (h < 48) return m % 60 ? `${h}h ${m % 60}m` : `${h}h`;
  return `${Math.round(h / 24)}d`;
}

export function stamp(t: string | null): string {
  return t ? new Date(t).toISOString().replace("T", " ").slice(0, 19) + " UTC" : "";
}

export function tokens(n: number | null): string {
  if (n === null) return "–";
  if (n >= 1e6) return (n / 1e6).toFixed(1) + "M";
  if (n >= 1e3) return Math.round(n / 1e3) + "k";
  return String(n);
}
