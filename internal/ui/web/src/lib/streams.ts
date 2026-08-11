import type { RunDetail } from "../api/types";

// Which `<agent>-<invocation>.stream.jsonl` artifacts are tailable, and in
// which order the tab strip shows them. Shared between App.tsx (which owns the
// Range-tail fetch on the poll) and components/LiveOutput.tsx (which renders
// the tabs), so it lives here rather than in either of them.
//
// Moved verbatim out of App.tsx: newest invocation per agent wins, in-flight
// agents (ActiveAgents, else CurrentAgent) are preferred, and a run with no
// in-flight agent falls back to the single most recently modified stream.

export type StreamFile = {
  agent: string;
  inv: number;
  name: string;
  modTime: string;
};

export function streamFiles(detail: RunDetail): StreamFile[] {
  const byAgent = new Map<string, StreamFile>();
  for (const file of detail.artifacts) {
    const matched = /^(.+)-(\d+)\.stream\.jsonl$/.exec(file.name);
    if (!matched) continue;
    const stream = {
      agent: matched[1],
      inv: Number.parseInt(matched[2], 10),
      name: file.name,
      modTime: file.modTime,
    };
    const current = byAgent.get(stream.agent);
    if (!current || stream.inv > current.inv) byAgent.set(stream.agent, stream);
  }
  const all = [...byAgent.values()].sort((a, b) => a.agent.localeCompare(b.agent));
  if (all.length === 0) return [];
  const state = detail.state;
  const wanted = state ? (state.ActiveAgents.length > 0 ? state.ActiveAgents : state.CurrentAgent ? [state.CurrentAgent] : []) : [];
  const picked = wanted.map((agent) => byAgent.get(agent)).filter((row): row is StreamFile => Boolean(row));
  if (picked.length > 0) return picked;
  return all.sort((a, b) => b.modTime.localeCompare(a.modTime)).slice(0, 1);
}
