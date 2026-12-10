import type { ReactNode } from "react";

import { since, stamp, type Lane, type Pull, type Snapshot } from "../status";
import { Card, Chip } from "./ui";

/** The machine's cap, each provider's budget and the dispatcher's switch, in the page's header. */
export function Shared({ snap }: { snap: Snapshot }) {
  const d = snap.dispatcher;
  return (
    <ul className="mt-3 flex flex-wrap items-center gap-2">
      <li>
        <Chip state={snap.machine.sessions < snap.machine.max_sessions ? "ok" : "warn"}>
          Machine: {snap.machine.sessions} of {snap.machine.max_sessions} sessions
        </Chip>
      </li>
      {snap.providers.map((p) => {
        const used = p.windows.map((w) => `${w.name} ${w.used_percent.toFixed(0)}%`).join(", ");
        return (
          <li key={p.name}>
            <Chip state={!p.configured ? "none" : p.routine_ok ? "ok" : p.urgent_ok ? "warn" : "crit"} title={p.why}>
              {p.name}: {!p.configured ? "no budget set" : `${used || "usage unknown"}, routine below ${p.routine}%`}
            </Chip>
          </li>
        );
      })}
      <li className="min-w-0">
        <Chip state={d.on ? "ok" : "none"} title={d.switch_reason}>
          Dispatcher {d.on ? "on" : "off"}
          {!d.config_enabled ? " (disabled in the configuration)" : ""}
        </Chip>
      </li>
      {d.switch_reason && <li className="min-w-0 text-small text-fg-2">{d.switch_reason}</li>}
      {d.hold && (
        <li className="min-w-0">
          <Chip state="warn" title={stamp(d.hold.at)}>
            Deploy hold by {d.hold.by}
            {d.hold.reason ? `: ${d.hold.reason}` : ""}
          </Chip>
        </li>
      )}
    </ul>
  );
}

/** One written repository, its work read left to right. */
export function LaneCard({ lane, now }: { lane: Lane; now: string }) {
  const places = lane.places
    .map((p) => `${p.provider}: ${p.workers}/${p.workers_max} workers, ${p.reviewers}/${p.reviewers_max} reviewers`)
    .join(" · ");
  return (
    <Card title={lane.repo} note={places}>
      <div className="mt-3 grid grid-cols-1 border-t border-line md:grid-cols-5">
        <Column title="Queue" empty="Nothing in Todo">
          {lane.queue.map((q) => (
            <Item key={q.issue} id={`#${q.issue}`} title={q.title}>
              {q.urgent && <Chip state="crit">Urgent</Chip>}
              {q.wait ? <Chip state="warn">{q.wait}</Chip> : <Chip state="ready">Can start</Chip>}
            </Item>
          ))}
        </Column>
        <Column title="Working" empty="Nobody at work">
          {lane.working.map((w) => (
            <Item key={w.issue} id={`#${w.issue}`} title={w.title}>
              <Meta title={stamp(w.opened_at)}>
                {w.agent} · {w.model ?? "default"} · claimed {since(w.opened_at, now)}
              </Meta>
              {w.pull && <Chip state="warn">{`Fixing #${w.pull}`}</Chip>}
              {w.paused && <Chip state="none">Paused</Chip>}
            </Item>
          ))}
        </Column>
        <Column title="Review" empty="Nothing in review">
          {lane.review.map((p) => (
            <PullItem key={p.issue} p={p} />
          ))}
        </Column>
        <Column title="Ready to land" empty="Nothing ready">
          {lane.ready.map((p) => (
            <PullItem key={p.issue} p={p} />
          ))}
        </Column>
        <Column title="Landed today" empty="Nothing yet (UTC)">
          {lane.landed.map((l) => (
            <Item key={l.pull} id={`#${l.pull}`} title={l.title}>
              <Meta title={stamp(l.merged_at)}>merged {since(l.merged_at, now)}</Meta>
            </Item>
          ))}
        </Column>
      </div>
    </Card>
  );
}

function PullItem({ p }: { p: Pull }) {
  return (
    <Item id={p.pull ? `#${p.pull}` : `#${p.issue}`} title={p.title}>
      {!p.pull && <Chip state="warn">Push (maintainer)</Chip>}
      <Meta>
        round {p.round} of {p.max_rounds}
        {p.reviewer ? ` · ${p.reviewer}${p.model ? ` ${p.model}` : ""}` : ""} · {p.open_findings} open
      </Meta>
      <Meta>checks: {p.checks || "unknown"}</Meta>
      {p.conflict && <Chip state="warn">Conflicts with base</Chip>}
    </Item>
  );
}

function Column({ title, empty, children }: { title: string; empty: string; children: ReactNode[] }) {
  return (
    <div className="min-w-0 border-t border-line px-(--pad) py-2.5 first:border-t-0 md:border-t-0 md:border-l md:first:border-l-0">
      <h3 className="text-small font-medium text-fg-2">
        {title} <span className="font-mono tabular-nums">{children.length}</span>
      </h3>
      {children.length === 0 ? <p className="mt-2 text-small text-fg-2">{empty}</p> : <ul className="mt-1">{children}</ul>}
    </div>
  );
}

function Item({ id, title, children }: { id: string; title: string; children: ReactNode }) {
  return (
    <li className="flex min-w-0 flex-col items-start gap-1 border-t border-line py-2 first:border-t-0">
      <span className="max-w-full truncate" title={title}>
        <span className="mr-2 font-mono tabular-nums">{id}</span>
        {title}
      </span>
      {children}
    </li>
  );
}

function Meta({ title, children }: { title?: string; children: ReactNode }) {
  return (
    <span className="text-small break-words text-fg-2" title={title}>
      {children}
    </span>
  );
}
