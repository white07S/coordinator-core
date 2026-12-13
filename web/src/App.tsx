import { useQuery } from "@tanstack/react-query";

import { LaneCard, Shared } from "./components/Lanes";
import { SchemeSwitch } from "./components/SchemeSwitch";
import { Card, Chip, Line, NUM, TD, Table, type State } from "./components/ui";
import { fetchStatus, since, stamp, tokens, until, type Claim, type Provider, type Snapshot } from "./status";

/** A runner that has not synced for this long is news (it syncs every few seconds). */
const RUNNER_QUIET_MS = 2 * 60 * 1000;

export function App() {
  const q = useQuery({ queryKey: ["status"], queryFn: fetchStatus, refetchInterval: 10_000 });
  const snap = q.data;

  return (
    <div className="min-h-screen bg-bg pb-16 text-body text-fg">
      <header className="border-b border-line bg-surface">
        <div className="mx-auto flex max-w-[1680px] flex-wrap items-center gap-x-4 gap-y-2 px-4 py-2.5">
          <div className="text-heading font-semibold tracking-tight">Coordinator</div>
          {snap && <span className="font-mono text-small text-fg-2">{snap.deployment}</span>}
          <div className="ml-auto flex items-center gap-3">
            {snap && (
              <span className="text-small text-fg-2" title={stamp(snap.at)}>
                Read {q.isError ? "before the last error" : "every 10s"}
              </span>
            )}
            <SchemeSwitch />
          </div>
        </div>
      </header>

      <main className="mx-auto flex max-w-[1680px] flex-col gap-(--gap) px-4">
        {q.isError && (
          <div role="alert" className="mt-(--pad) flex items-center gap-2 rounded-l border border-card-line bg-surface px-(--pad) py-2.5">
            <Chip state="crit">No answer</Chip>
            <span className="text-fg-2">{String(q.error.message)}. {snap ? "What is shown is the last answer." : ""}</span>
          </div>
        )}
        {!snap && !q.isError && <p className="pt-(--pad) text-fg-2">Reading the coordinator…</p>}
        {snap && <Page snap={snap} />}
      </main>
    </div>
  );
}

/** A claim's state; a pull request in conflict with its base, and the round resolving it. */
function ClaimChip({ c, at }: { c: Claim; at: string }) {
  const pr = c.pull ? ` #${c.pull}` : "";
  if (c.state === "working") return <Chip state="ok">Working</Chip>;
  if (c.handoff)
    return (
      <Chip state="warn" title={`Commit ${c.handoff.slice(0, 12)} changes .github/workflows: a maintainer pushes it (coordinator handoff-push)`}>
        Push (maintainer)
      </Chip>
    );
  if (c.fixing === "conflict") return <Chip state="warn" title="The worker is merging the base and resolving the conflicts">{`Resolving${pr}`}</Chip>;
  if (c.fixing === "changes" && !c.held) return <Chip state="ready" title="The worker is fixing the owner's review">{`Fixing${pr}`}</Chip>;
  if (c.fixing === "checks") return <Chip state="warn" title="The worker is making the failed checks pass">{`Fixing checks${pr}`}</Chip>;
  if (c.waiting) {
    const why = { unstarted: "did not start", unpushed: "ended without a new head", unanswered: "ended with a finding unanswered" }[c.waiting];
    return <Chip state="warn" title={`The fix round ${why}: remove changes-requested from the issue and add it again`}>{`Changes waiting${pr}`}</Chip>;
  }
  if (c.held) return <Chip state="warn" title={`The fix round waits: ${c.held}`}>{`Changes held${pr}`}</Chip>;
  if (c.conflict_since)
    return (
      <Chip state="warn" title={`Conflicts with its base since ${stamp(c.conflict_since)} (${since(c.conflict_since, at)})`}>
        {`Conflict${pr}`}
      </Chip>
    );
  if (c.checks_red_since)
    return (
      <Chip state="warn" title={`Checks failing on its head since ${stamp(c.checks_red_since)} (${since(c.checks_red_since, at)})`}>
        {`Checks red${pr}`}
      </Chip>
    );
  if (c.skipped) {
    const why = {
      conflict: "the pull request no longer conflicts with its base",
      findings: "no blocking finding is open",
      checks: "the checks are green",
    }[c.skipped];
    return <Chip state="ready" title={`A fix round was not started: ${why}`}>{`Review${pr}`}</Chip>;
  }
  return <Chip state="ready">{`Review${pr}`}</Chip>;
}

function Page({ snap }: { snap: Snapshot }) {
  const look = attention(snap);
  return (
    <>
      <div className="pt-(--pad)">
        <h1 className="text-balance text-title font-semibold leading-tight tracking-tight">
          {look.length === 0 ? "Nothing needs a look" : look.length === 1 ? "One thing needs a look" : `${look.length} things need a look`}
        </h1>
        <p className="mt-1 text-fg-2">
          Dispatcher {snap.dispatcher.on ? "on" : "off"} · {plural(snap.claims.length, "open claim")} ·{" "}
          {plural(snap.sessions.filter((s) => !s.ended_at).length, "live session")} · as of {stamp(snap.at)}
        </p>
        <Shared snap={snap} />
        {look.length > 0 && (
          <ul className="mt-3 flex flex-wrap gap-2">
            {look.map((l) => (
              <li key={l.text}>
                <Chip state={l.state}>{l.text}</Chip>
              </li>
            ))}
          </ul>
        )}
      </div>

      {snap.lanes.map((l) => (
        <LaneCard key={l.repo} lane={l} now={snap.at} />
      ))}

      <div className="grid grid-cols-1 gap-(--gap) sm:grid-cols-2 xl:grid-cols-4">
        <DispatcherCard snap={snap} />
        <LeaderCard snap={snap} />
        <OutboxCard snap={snap} />
        <SyncCard snap={snap} />
      </div>

      <div className="grid grid-cols-1 gap-(--gap) lg:grid-cols-2">
        {snap.providers.map((p) => (
          <ProviderCard key={p.name} p={p} now={snap.at} />
        ))}
      </div>

      <ClaimsCard snap={snap} />
      <SessionsCard snap={snap} />

      <div className="grid grid-cols-1 gap-(--gap) lg:grid-cols-2">
        <FailedCard snap={snap} />
        <EventsCard snap={snap} />
      </div>
    </>
  );
}

type Look = { state: State; text: string };

/** What needs the owner's look, most serious first. */
function attention(snap: Snapshot): Look[] {
  const out: Look[] = [];
  for (const p of snap.providers) {
    if (p.login?.health === "failed") out.push({ state: "crit", text: `${p.name}: login failed` });
    else if (p.login?.health === "expiring") out.push({ state: "warn", text: `${p.name}: login expires ${until(p.login.expires_at, snap.at)}` });
    if (p.configured && !p.urgent_ok && p.login?.health !== "failed") out.push({ state: "crit", text: `${p.name}: no work at all` });
    else if (p.configured && !p.routine_ok && p.login?.health !== "failed") out.push({ state: "warn", text: `${p.name}: routine work held` });
  }
  if (snap.outbox.dead > 0) out.push({ state: "crit", text: `${plural(snap.outbox.dead, "write")} failed` });
  if (!snap.leader.held) out.push({ state: "crit", text: "no leader" });
  for (const m of snap.mirror) if (!m.fresh) out.push({ state: "warn", text: `${m.repo}: mirror polled ${since(m.polled_at, snap.at)}` });
  for (const r of snap.runners)
    if (Date.parse(snap.at) - Date.parse(r.at) > RUNNER_QUIET_MS) out.push({ state: "warn", text: `runner ${r.name}: last sync ${since(r.at, snap.at)}` });
  const order: State[] = ["crit", "warn", "ready", "ok", "none"];
  return out.sort((a, b) => order.indexOf(a.state) - order.indexOf(b.state));
}

function plural(n: number, word: string) {
  return `${n} ${word}${n === 1 ? "" : "s"}`;
}

function Big({ children }: { children: React.ReactNode }) {
  return <div className="px-(--pad) pt-2 text-title font-semibold leading-tight tracking-tight">{children}</div>;
}

function Lines({ children }: { children: React.ReactNode }) {
  return <div className="px-(--pad) pt-3 pb-(--pad)">{children}</div>;
}

function DispatcherCard({ snap }: { snap: Snapshot }) {
  const d = snap.dispatcher;
  return (
    <Card
      title="Dispatcher"
      aside={
        <Chip state={d.hold ? "warn" : d.on ? "ok" : "none"}>
          {d.hold ? "Held for a deploy" : d.on ? "Starting sessions" : "Starts nothing"}
        </Chip>
      }
    >
      <Big>{d.hold ? "Held" : d.on ? "On" : "Off"}</Big>
      <Lines>
        <Line label="Configuration">{d.config_enabled ? "enabled" : "disabled"}</Line>
        <Line label="Owner's switch">{d.switch_known ? (d.switch ? "on" : "off") : "not set (off)"}</Line>
        <Line label="Switched">
          {d.switch_at ? (
            <span title={stamp(d.switch_at)}>
              {since(d.switch_at, snap.at)}
              {d.switch_by ? ` by ${d.switch_by}` : ""}
            </span>
          ) : (
            "never"
          )}
        </Line>
        <Line label="Why">{d.switch_reason || "–"}</Line>
        {d.hold && (
          <>
            <Line label="Deploy hold">
              <span title={stamp(d.hold.at)}>
                {since(d.hold.at, snap.at)} by {d.hold.by}
              </span>
            </Line>
            <Line label="Held because">{d.hold.reason || "–"}</Line>
          </>
        )}
      </Lines>
    </Card>
  );
}

function LeaderCard({ snap }: { snap: Snapshot }) {
  const l = snap.leader;
  return (
    <Card title="Leader lease" aside={<Chip state={l.held ? "ok" : "crit"}>{l.held ? "Held" : "Not held"}</Chip>}>
      <Big>
        <span className="font-mono tabular-nums">fence {l.fence}</span>
      </Big>
      <Lines>
        <Line label="Lease" mono>
          {l.name}
        </Line>
        <Line label="Holder" mono>
          <span title={l.holder ?? ""}>{l.holder ? l.holder.slice(0, 8) : "nobody"}</span>
        </Line>
        <Line label="Expires" mono>
          <span title={stamp(l.lease_until)}>{until(l.lease_until, snap.at)}</span>
        </Line>
      </Lines>
    </Card>
  );
}

function OutboxCard({ snap }: { snap: Snapshot }) {
  const o = snap.outbox;
  const cells: { label: string; n: number; note: string }[] = [
    { label: "Pending", n: o.pending + o.inflight, note: o.inflight ? `${o.inflight} in flight` : "to GitHub" },
    { label: "Would write", n: o.held, note: "outside the write scope" },
    { label: "Failed", n: o.dead, note: "given up" },
  ];
  return (
    <Card title="Outbox" aside={<Chip state={o.dead ? "crit" : "ok"}>{o.dead ? "Writes failed" : "No failures"}</Chip>}>
      <div className="grid grid-cols-3 gap-3 px-(--pad) pt-3 pb-(--pad)">
        {cells.map((c) => (
          <div key={c.label} className="flex min-w-0 flex-col gap-0.5">
            <span className="text-small text-fg-2">{c.label}</span>
            <span className="font-mono text-title font-semibold tabular-nums">{c.n}</span>
            <span className="text-tiny text-fg-2">{c.note}</span>
          </div>
        ))}
      </div>
    </Card>
  );
}

function SyncCard({ snap }: { snap: Snapshot }) {
  return (
    <Card title="Last sync" note="GitHub mirror and runners">
      <Lines>
        {snap.mirror.map((m) => (
          <Line key={m.repo} label={m.repo}>
            <span className="inline-flex items-center gap-2" title={m.streams.map((s) => `${s.name}: ${stamp(s.updated_at)}`).join("\n")}>
              <span className="font-mono tabular-nums">{since(m.polled_at, snap.at)}</span>
              <Chip state={m.fresh ? "ok" : "warn"}>{m.fresh ? "Fresh" : "Stale"}</Chip>
            </span>
          </Line>
        ))}
        {snap.mirror.length === 0 && <Line label="Mirror">never polled</Line>}
        {snap.runners.map((r) => (
          <Line key={r.name} label={`Runner (${r.name})`} mono>
            <span title={stamp(r.at)}>{since(r.at, snap.at)}</span>
          </Line>
        ))}
        {snap.runners.length === 0 && <Line label="Runner">never synced</Line>}
      </Lines>
    </Card>
  );
}

const HEALTH: Record<string, { state: State; label: string }> = {
  ok: { state: "ok", label: "Logged in" },
  expiring: { state: "warn", label: "Expiring" },
  failed: { state: "crit", label: "Failed" },
  unknown: { state: "none", label: "Unknown" },
};

function ProviderCard({ p, now }: { p: Provider; now: string }) {
  const gate: { state: State; label: string } = !p.configured
    ? { state: "none", label: "No budget set" }
    : p.routine_ok
      ? { state: "ok", label: "Taking work" }
      : p.urgent_ok
        ? { state: "warn", label: "Urgent only" }
        : { state: "crit", label: "No work" };
  return (
    <Card
      title={p.name === "claude" ? "Claude" : p.name === "codex" ? "Codex" : p.name}
      note={p.configured ? `routine below ${p.routine}%, urgent below ${p.urgent}%` : undefined}
      aside={<Chip state={gate.state}>{gate.label}</Chip>}
    >
      <Table
        minW="min-w-[340px]"
        head={[{ label: "Window" }, { label: "Used", right: true }, { label: "Resets", right: true }, { label: "Measured", right: true }]}
        empty={p.windows.length === 0 ? "No reading yet: every window is unknown." : undefined}
      >
        {p.windows.map((w) => (
          <tr key={w.name}>
            <td className={TD}>
              {w.name}
              {w.required && <span className="ml-2 text-small text-fg-2">gates work</span>}
            </td>
            <td className={`${NUM} font-semibold`}>{w.used_percent.toFixed(0)}%</td>
            <td className={NUM} title={stamp(w.resets_at)}>
              {until(w.resets_at, now)}
            </td>
            <td className={NUM} title={stamp(w.measured_at)}>
              {since(w.measured_at, now)}
            </td>
          </tr>
        ))}
      </Table>
      <div className="mt-auto flex flex-col gap-1 border-t border-line px-(--pad) py-2.5">
        {p.why && <p className="text-fg-2">{p.why}</p>}
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
          <span className="text-fg-2">Login</span>
          {p.login ? (
            <>
              <Chip state={HEALTH[p.login.health].state}>{HEALTH[p.login.health].label}</Chip>
              {p.login.reason && <span className="text-fg-2">{p.login.reason}</span>}
              <span className="ml-auto font-mono text-small text-fg-2 tabular-nums">
                {p.login.expires_at ? `expires ${until(p.login.expires_at, now)} · ` : ""}checked {since(p.login.checked_at, now)}
              </span>
            </>
          ) : (
            <span className="text-fg-2">not watched</span>
          )}
        </div>
      </div>
    </Card>
  );
}

/** A wide table on a wide screen; on a phone the same rows are a list (PhoneList). */
function WideTable(props: Parameters<typeof Table>[0]) {
  return (
    <div className="hidden md:block">
      <Table {...props} />
    </div>
  );
}

function PhoneList({ children, empty }: { children: React.ReactNode[]; empty: string }) {
  return (
    <ul className="mt-3 md:hidden">
      {children}
      {children.length === 0 && <li className="border-t border-line px-(--pad) py-3 text-fg-2">{empty}</li>}
    </ul>
  );
}

function ClaimsCard({ snap }: { snap: Snapshot }) {
  return (
    <Card title="Open claims" note={plural(snap.claims.length, "claim")}>
      <PhoneList empty="Nobody holds an issue.">
        {snap.claims.map((c) => (
          <li key={`${c.repo}#${c.issue}`} className="flex flex-col gap-1 border-t border-line px-(--pad) py-2.5">
            <div className="flex items-center justify-between gap-2">
              <span className="min-w-0 truncate font-mono tabular-nums">
                {c.repo}#{c.issue}
              </span>
              <ClaimChip c={c} at={snap.at} />
            </div>
            {c.title && <span className="truncate text-fg-2">{c.title}</span>}
            <span className="font-mono text-small text-fg-2 tabular-nums">
              {c.agent} · fence {c.fence} · {since(c.opened_at, snap.at)} · lease {c.lease_until ? until(c.lease_until, snap.at) : "–"} ·{" "}
              {tokens(c.tokens)} tokens · {c.session_id ? c.session_id.slice(0, 8) : "no session"}
            </span>
          </li>
        ))}
      </PhoneList>
      <WideTable
        minW="min-w-[1080px]"
        head={[
          { label: "Issue" },
          { label: "Agent" },
          { label: "State" },
          { label: "Fence", right: true },
          { label: "Age", right: true },
          { label: "Last activity", right: true },
          { label: "Lease", right: true },
          { label: "Session" },
          { label: "Tokens", right: true },
        ]}
        empty={snap.claims.length === 0 ? "Nobody holds an issue." : undefined}
      >
        {snap.claims.map((c) => (
          <tr key={`${c.repo}#${c.issue}`}>
            <td className={`${TD} max-w-[420px] truncate`}>
              <span className="font-mono tabular-nums">
                {c.repo}#{c.issue}
              </span>
              {c.title && <span className="ml-2 text-fg-2">{c.title}</span>}
            </td>
            <td className={TD}>{c.agent}</td>
            <td className={TD}>
              <ClaimChip c={c} at={snap.at} />
            </td>
            <td className={NUM}>{c.fence}</td>
            <td className={NUM} title={stamp(c.opened_at)}>
              {since(c.opened_at, snap.at)}
            </td>
            <td className={NUM} title={stamp(c.last_activity_at)}>
              {since(c.last_activity_at, snap.at)}
            </td>
            <td className={NUM} title={stamp(c.lease_until)}>
              {c.lease_until ? until(c.lease_until, snap.at) : "–"}
            </td>
            <td className={`${TD} font-mono`} title={c.session_id ?? ""}>
              {c.session_id ? c.session_id.slice(0, 8) : "–"}
            </td>
            <td className={NUM}>{tokens(c.tokens)}</td>
          </tr>
        ))}
      </WideTable>
    </Card>
  );
}

const SESSION: Record<string, State> = { starting: "ready", running: "ok", ended: "none", failed: "warn", dead: "crit" };

function SessionsCard({ snap }: { snap: Snapshot }) {
  return (
    <Card title="Dispatcher sessions" note="open, and ended in the last 24 hours">
      <PhoneList empty="No session started by the dispatcher in the last day.">
        {snap.sessions.map((s) => (
          <li key={s.id} className="flex flex-col gap-1 border-t border-line px-(--pad) py-2.5">
            <div className="flex items-center justify-between gap-2">
              <span className="min-w-0 truncate font-mono tabular-nums">{s.repo ? `${s.repo}#${s.issue}` : "–"}</span>
              <Chip state={SESSION[s.state] ?? "none"}>{s.state}</Chip>
            </div>
            <span className="font-mono text-small text-fg-2 tabular-nums">
              {s.agent} · {s.model ?? "default"} · started {since(s.started_at, snap.at)}
              {s.activity ? ` · ${s.activity} ${since(s.activity_at, snap.at)}` : ""}
              {s.gone_at ? ` · gone ${since(s.gone_at, snap.at)}` : ""}
              {s.ended_at ? ` · ended ${since(s.ended_at, snap.at)}${s.end_reason ? `: ${s.end_reason}` : ""}` : ""}
            </span>
          </li>
        ))}
      </PhoneList>
      <WideTable
        minW="min-w-[1080px]"
        head={[
          { label: "Issue" },
          { label: "Agent" },
          { label: "Model" },
          { label: "State" },
          { label: "Activity" },
          { label: "Started", right: true },
          { label: "Last seen", right: true },
          { label: "Gone", right: true },
          { label: "Ended" },
        ]}
        empty={snap.sessions.length === 0 ? "No session started by the dispatcher in the last day." : undefined}
      >
        {snap.sessions.map((s) => (
          <tr key={s.id}>
            <td className={`${TD} font-mono tabular-nums`} title={s.id}>
              {s.repo ? `${s.repo}#${s.issue}` : "–"}
            </td>
            <td className={TD}>{s.agent}</td>
            <td className={`${TD} text-fg-2`}>{s.model ?? "default"}</td>
            <td className={TD}>
              <Chip state={SESSION[s.state] ?? "none"}>{s.state}</Chip>
            </td>
            <td className={`${TD} text-fg-2`} title={stamp(s.activity_at)}>
              {s.activity ? `${s.activity} ${since(s.activity_at, snap.at)}` : "–"}
            </td>
            <td className={NUM} title={stamp(s.started_at)}>
              {since(s.started_at, snap.at)}
            </td>
            <td className={NUM} title={stamp(s.last_seen_at)}>
              {s.last_seen_at ? since(s.last_seen_at, snap.at) : "–"}
            </td>
            <td className={NUM} title={stamp(s.gone_at)}>
              {s.gone_at ? since(s.gone_at, snap.at) : "–"}
            </td>
            <td className={`${TD} text-fg-2`} title={stamp(s.ended_at)}>
              {s.ended_at ? `${since(s.ended_at, snap.at)}${s.end_reason ? `: ${s.end_reason}` : ""}` : "–"}
            </td>
          </tr>
        ))}
      </WideTable>
    </Card>
  );
}

function FailedCard({ snap }: { snap: Snapshot }) {
  const f = snap.outbox.failed;
  return (
    <Card title="Failed writes" note="the last five the outbox gave up on">
      <Table
        minW="min-w-[520px]"
        head={[{ label: "Write" }, { label: "For" }, { label: "Tries", right: true }, { label: "Error" }]}
        empty={f.length === 0 ? "No write has failed." : undefined}
      >
        {f.map((w) => (
          <tr key={w.id}>
            <td className={TD} title={stamp(w.created_at)}>
              {w.kind}
            </td>
            <td className={`${TD} font-mono`}>{w.order_key}</td>
            <td className={NUM}>{w.attempts}</td>
            <td className={`${TD} max-w-[360px] truncate text-fg-2`} title={w.error ?? ""}>
              {w.error ?? "–"}
            </td>
          </tr>
        ))}
      </Table>
    </Card>
  );
}

function EventsCard({ snap }: { snap: Snapshot }) {
  return (
    <Card title="Recent events" note="the audit log; notices themselves go to the notifier">
      <Table
        minW="min-w-[520px]"
        head={[{ label: "When", right: true }, { label: "What" }, { label: "By" }, { label: "Issue" }]}
        empty={snap.events.length === 0 ? "Nothing logged yet." : undefined}
      >
        {snap.events.map((e, i) => (
          <tr key={i}>
            <td className={NUM} title={stamp(e.at)}>
              {since(e.at, snap.at)}
            </td>
            <td className={`${TD} font-mono`}>{e.action}</td>
            <td className={`${TD} text-fg-2`}>{e.actor}</td>
            <td className={`${TD} font-mono tabular-nums`}>{e.repo ? `${e.repo}#${e.issue ?? ""}` : "–"}</td>
          </tr>
        ))}
      </Table>
    </Card>
  );
}
