import type { ReactNode } from "react";

export type State = "ok" | "ready" | "warn" | "crit" | "none";

const MARK: Record<State, string> = {
  ok: "rounded-full bg-ok",
  ready: "rounded-full border-2 border-ok",
  warn: "bg-warn",
  crit: "rotate-45 bg-crit",
  none: "rounded-full border-2 border-fg-3",
};

/** State is a label with a shape, never colour alone (DESIGN.md, State). */
export function Chip({ state, children, title }: { state: State; children: ReactNode; title?: string }) {
  return (
    <span title={title} className="inline-flex items-center gap-1.5 whitespace-nowrap rounded-s bg-surface-2 px-2 py-0.5 text-small font-medium">
      <i aria-hidden className={`size-2 flex-none ${MARK[state]}`} />
      {children}
    </span>
  );
}

/** A card. It fills the height of its grid row, so boxes in a row stay even. */
export function Card({ title, note, aside, children }: { title: string; note?: ReactNode; aside?: ReactNode; children: ReactNode }) {
  return (
    <section className="flex h-full min-w-0 flex-col rounded-l border border-card-line bg-surface shadow-card">
      <div className="flex flex-wrap items-baseline gap-x-3 gap-y-1 px-(--pad) pt-(--pad)">
        <h2 className="text-heading font-semibold">{title}</h2>
        {note && <span className="text-small text-fg-2">{note}</span>}
        {aside && <span className="ml-auto">{aside}</span>}
      </div>
      {children}
    </section>
  );
}

/** A label and its value on one line, the value in mono when it is a figure. */
export function Line({ label, children, mono }: { label: string; children: ReactNode; mono?: boolean }) {
  return (
    <div className="flex items-baseline justify-between gap-3 border-t border-line py-1.5 first:border-t-0">
      <span className="text-fg-2">{label}</span>
      <span className={`min-w-0 truncate text-right ${mono ? "font-mono tabular-nums" : ""}`}>{children}</span>
    </div>
  );
}

export function Table({ head, children, minW, empty }: { head: { label: string; right?: boolean }[]; children: ReactNode; minW: string; empty?: string }) {
  return (
    <div className="mt-3 overflow-x-auto">
      <table className={`w-full border-collapse ${minW}`}>
        <thead>
          <tr className="text-small text-fg-2">
            {head.map((h) => (
              <th key={h.label} className={`h-(--row-h) whitespace-nowrap border-t border-line px-3 font-medium first:pl-(--pad) last:pr-(--pad) ${h.right ? "text-right" : "text-left"}`}>
                {h.label}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>{children}</tbody>
      </table>
      {empty && <p className="border-t border-line px-(--pad) py-3 text-fg-2">{empty}</p>}
    </div>
  );
}

export const TD = "h-(--row-h) whitespace-nowrap border-t border-line px-3 first:pl-(--pad) last:pr-(--pad)";
export const NUM = `${TD} text-right font-mono tabular-nums`;
