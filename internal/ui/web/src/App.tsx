import { useEffect, useMemo, useRef, useState } from "react";
import type { ActivityStatus, ArtifactFile, BranchResult, Graph, GraphEdge, GraphNode, RunDetail, RunSummary } from "./api/types";
import { applyTail, createTailState, resetTail, type TailState } from "./lib/tail";
import { formatCost, statusToken } from "./lib/status";

const POLL_MS = 2000;
const TAIL_WINDOW = 65536;
const WAITING_PHASES = new Set(["waiting_human", "waiting_signal"]);

type StreamFile = {
  agent: string;
  inv: number;
  name: string;
  modTime: string;
};

function fmtTime(value: string | null): string {
  return value ? `${value.replace("T", " ").replace("Z", "")} UTC` : "—";
}

function routeWorkflowId(): string | null {
  const matched = window.location.hash.match(/^#\/run\/(.+)$/);
  return matched ? decodeURIComponent(matched[1]) : null;
}

function streamFiles(detail: RunDetail): StreamFile[] {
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

function errorRows(detail: RunDetail): string[] {
  return [detail.stateError, detail.resultError, detail.graphError, detail.activitiesError].filter((row): row is string => Boolean(row));
}

function statusClass(status: string): string {
  return `token-${statusToken(status)}`;
}

function costText(input: { CostKnown: boolean; CostUSD: number } | null): string {
  return input ? formatCost(input.CostKnown, input.CostUSD) : "cost unknown";
}

function StatusPill({ status }: { status: string }) {
  return <span className={`pill ${statusClass(status)}`}>{status}</span>;
}

function buildGraphLayout(graph: Graph): {
  nodes: Array<{ node: GraphNode; x: number; y: number }>;
  extras: { end: { x: number; y: number }; wild?: { x: number; y: number } };
  edges: Array<{ edge: GraphEdge; fromX: number; fromY: number; toX: number; toY: number; arc: boolean }>;
  width: number;
  height: number;
} {
  const NW = 130;
  const NH = 44;
  const CW = 200;
  const RH = 78;
  const M = 24;
  const byId = new Map(graph.nodes.map((node) => [node.id, node]));
  const col = new Map<string, number>();
  graph.nodes.forEach((node) => {
    if (node.start) col.set(node.id, 0);
  });
  const fwd = graph.edges.filter(
    (edge) => !edge.loop && byId.get(edge.from)?.kind === "agent" && byId.get(edge.to)?.kind === "agent",
  );
  const adj = new Map<string, GraphEdge[]>();
  fwd.forEach((edge) => {
    const list = adj.get(edge.from) ?? [];
    list.push(edge);
    adj.set(edge.from, list);
  });
  const visitOrder = graph.nodes
    .filter((node) => node.kind === "agent" && node.start)
    .concat(graph.nodes.filter((node) => node.kind === "agent" && !node.start))
    .map((node) => node.id);
  const color = new Map<string, number>();
  const back = new Set<GraphEdge>();
  for (const startId of visitOrder) {
    if (color.get(startId)) continue;
    const stack: Array<{ id: string; i: number }> = [{ id: startId, i: 0 }];
    color.set(startId, 1);
    while (stack.length > 0) {
      const top = stack[stack.length - 1];
      const edges = adj.get(top.id) ?? [];
      if (top.i < edges.length) {
        const edge = edges[top.i++];
        if (color.get(edge.to) === 1) back.add(edge);
        else if (!color.get(edge.to)) {
          color.set(edge.to, 1);
          stack.push({ id: edge.to, i: 0 });
        }
      } else {
        color.set(top.id, 2);
        stack.pop();
      }
    }
  }
  const relax = fwd.filter((edge) => !back.has(edge));
  let changed = true;
  let guard = 0;
  while (changed && guard++ < 100) {
    changed = false;
    for (const edge of relax) {
      const from = col.get(edge.from);
      if (from === undefined) continue;
      const wanted = from + 1;
      const current = col.get(edge.to) ?? -1;
      if (current < wanted) {
        col.set(edge.to, wanted);
        changed = true;
      }
    }
  }
  let maxCol = 0;
  graph.nodes.forEach((node) => {
    if (node.kind !== "agent") return;
    if (!col.has(node.id)) col.set(node.id, 0);
    maxCol = Math.max(maxCol, col.get(node.id) ?? 0);
  });
  const lastCol = maxCol + 1;
  graph.nodes.forEach((node) => {
    if (node.kind === "human") col.set(node.id, lastCol);
  });
  const hasWild = graph.edges.some((edge) => edge.from === "*");
  col.set("__end__", lastCol);
  if (hasWild) col.set("__wild__", maxCol);
  const rows = new Map<number, number>();
  const pos = new Map<string, { x: number; y: number }>();
  const ids = graph.nodes.map((node) => node.id).concat(["__end__"]);
  if (hasWild) ids.push("__wild__");
  for (const id of ids) {
    const c = col.get(id) ?? 0;
    const r = rows.get(c) ?? 0;
    rows.set(c, r + 1);
    pos.set(id, { x: M + c * CW, y: M + r * RH });
  }
  let deepest = 0;
  rows.forEach((row) => {
    deepest = Math.max(deepest, row);
  });
  const isBackward = (edge: GraphEdge): boolean => {
    const from = byId.get(edge.from);
    const to = byId.get(edge.to);
    if (!from || !to || from.kind !== "agent" || to.kind !== "agent") return false;
    const fromCol = col.get(edge.from);
    const toCol = col.get(edge.to);
    return fromCol !== undefined && toCol !== undefined && toCol <= fromCol;
  };
  const hasLoop = graph.edges.some((edge) => edge.loop || isBackward(edge));
  const width = M * 2 + lastCol * CW + NW;
  const height = M * 2 + deepest * RH - (RH - NH) + (hasLoop ? 46 : 0);
  const edges = graph.edges
    .map((edge) => {
      const from = pos.get(edge.from === "*" ? "__wild__" : edge.from);
      const to = pos.get(edge.to);
      if (!from || !to) return null;
      return { edge, fromX: from.x, fromY: from.y, toX: to.x, toY: to.y, arc: Boolean(edge.loop || isBackward(edge)) };
    })
    .filter((row): row is NonNullable<typeof row> => Boolean(row));
  return {
    nodes: graph.nodes.map((node) => {
      const p = pos.get(node.id)!;
      return { node, x: p.x, y: p.y };
    }),
    extras: { end: pos.get("__end__")!, wild: hasWild ? pos.get("__wild__") : undefined },
    edges,
    width,
    height,
  };
}

function GraphPanel({ detail }: { detail: RunDetail }) {
  if (!detail.graph || detail.graph.nodes.length === 0) return null;
  const state = detail.state;
  const result = detail.result;
  const layout = buildGraphLayout(detail.graph);
  const active = new Set(state?.ActiveAgents.length ? state.ActiveAgents : state?.CurrentAgent ? [state.CurrentAgent] : []);
  return (
    <section className="panel">
      <h2>Workflow graph</h2>
      <div className="graph-scroll">
        <svg viewBox={`0 0 ${layout.width} ${layout.height}`}>
          <defs>
            <marker id="arrow" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse">
              <path d="M0 0L10 5L0 10z" fill="var(--ink-faint)" />
            </marker>
          </defs>
          {layout.edges.map(({ edge, fromX, fromY, toX, toY, arc }, idx) => {
            const x1 = fromX + 130;
            const y1 = fromY + 22;
            const x2 = toX;
            const y2 = toY + 22;
            const mx = (x1 + x2) / 2;
            const path = arc
              ? `M${fromX + 65} ${fromY + 44} C${fromX + 65} ${layout.height - 12} ${toX + 65} ${layout.height - 12} ${toX + 65} ${toY + 44}`
              : `M${x1} ${y1} C${mx} ${y1} ${mx} ${y2} ${x2} ${y2}`;
            const token = edge.loop ? "warning" : statusToken(edge.on || "");
            return (
              <g key={`${edge.from}-${edge.to}-${edge.on}-${idx}`}>
                <path className={`edge token-${token} ${edge.from === "*" ? "dashed" : ""}`} d={path} markerEnd="url(#arrow)" />
                <text className="edge-label" x={(x1 + x2) / 2} y={(y1 + y2) / 2 - 8} textAnchor="middle">
                  {edge.on}
                  {edge.wait ? ` · wait ${edge.wait}` : ""}
                  {edge.signal ? ` · signal ${edge.signal}` : ""}
                </text>
              </g>
            );
          })}
          {layout.nodes.map(({ node, x, y }) => {
            const nodeStatus = state?.Agents?.[node.id]?.LastStatus;
            const token = node.kind === "human" && state?.Phase === "waiting_human" ? "waiting" : nodeStatus ? statusToken(nodeStatus) : "idle";
            const pulse = active.has(node.id) && state?.Phase === "running";
            return (
              <g key={node.id} className={pulse ? "pulse" : ""}>
                <rect x={x} y={y} width={130} height={44} rx={3} className={`node token-${token}`} />
                <text x={x + 65} y={y + 18} textAnchor="middle" className="node-title">
                  {node.id}
                </text>
                <text x={x + 65} y={y + 33} textAnchor="middle" className="edge-label">
                  {node.kind === "human" ? "human" : node.harness || "agent"}
                </text>
              </g>
            );
          })}
          <g>
            <circle cx={layout.extras.end.x + 65} cy={layout.extras.end.y + 22} r={16} className={`end token-${statusToken(result?.Outcome ?? "")}`} />
            <text x={layout.extras.end.x + 65} y={layout.extras.end.y + 26} textAnchor="middle" className="edge-label">
              end
            </text>
          </g>
          {layout.extras.wild ? (
            <g>
              <circle cx={layout.extras.wild.x + 65} cy={layout.extras.wild.y + 22} r={12} className="wild" />
              <text x={layout.extras.wild.x + 65} y={layout.extras.wild.y + 26} textAnchor="middle" className="edge-label">
                *
              </text>
            </g>
          ) : null}
        </svg>
      </div>
    </section>
  );
}

function BranchTable({ branches }: { branches: BranchResult[] }) {
  return (
    <table>
      <thead>
        <tr>
          <th>branch</th>
          <th>status</th>
          <th>git branch</th>
          <th>message</th>
        </tr>
      </thead>
      <tbody>
        {branches.map((branch, index) => (
          <tr key={`${branch.Agent}-${index}`}>
            <td>{branch.Agent}</td>
            <td>
              <StatusPill status={branch.Error ? "FAILED" : branch.Status || "—"} />
            </td>
            <td className="mono-wrap">{branch.Branch || "—"}</td>
            <td className="mono-wrap">{branch.Error || branch.Message || "—"}</td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

function App() {
  const [workflowId, setWorkflowId] = useState<string | null>(() => routeWorkflowId());
  const [runs, setRuns] = useState<RunSummary[]>([]);
  const [detail, setDetail] = useState<RunDetail | null>(null);
  const [conn, setConn] = useState("connecting…");
  const [tailPick, setTailPick] = useState<string | null>(null);
  const [tailVersion, setTailVersion] = useState(0);
  const [answerDrafts, setAnswerDrafts] = useState<Record<string, string>>({});
  const [answerNote, setAnswerNote] = useState("");
  const [answerSending, setAnswerSending] = useState(false);
  const [dismissedErrors, setDismissedErrors] = useState<Set<string>>(new Set());
  const tailsRef = useRef<Record<string, TailState>>({});
  const streamBoxRef = useRef<HTMLDivElement | null>(null);

  const streamCandidates = useMemo(() => (detail ? streamFiles(detail) : []), [detail]);
  const selectedStream = useMemo(() => {
    if (streamCandidates.length === 0) return null;
    return streamCandidates.find((item) => item.agent === tailPick) ?? streamCandidates[0];
  }, [streamCandidates, tailPick]);

  useEffect(() => {
    const onHash = (): void => {
      const next = routeWorkflowId();
      setWorkflowId(next);
      setDetail(null);
      setTailPick(null);
      setAnswerNote("");
      tailsRef.current = {};
    };
    window.addEventListener("hashchange", onHash);
    return () => window.removeEventListener("hashchange", onHash);
  }, []);

  useEffect(() => {
    let active = true;
    const tick = async (): Promise<void> => {
      try {
        const target = workflowId ? `/api/runs/${encodeURIComponent(workflowId)}` : "/api/runs";
        const response = await fetch(target);
        if (!response.ok) throw new Error(`${response.status}: ${await response.text()}`);
        setConn("live · polling 2s");
        if (!active) return;
        if (workflowId) {
          const value = (await response.json()) as RunDetail;
          setDetail(value);
          setDismissedErrors((current) => {
            const stillPresent = new Set(errorRows(value));
            const next = new Set<string>();
            current.forEach((row) => {
              if (stillPresent.has(row)) next.add(row);
            });
            return next;
          });
        } else {
          const value = (await response.json()) as { runs: RunSummary[] };
          setRuns(value.runs ?? []);
        }
      } catch (error) {
        setConn(`unreachable: ${(error as Error).message}`);
      }
    };
    void tick();
    const timer = window.setInterval(() => void tick(), POLL_MS);
    return () => {
      active = false;
      window.clearInterval(timer);
    };
  }, [workflowId]);

  useEffect(() => {
    if (!detail || !selectedStream) return;
    const tail = tailsRef.current[selectedStream.name] ?? createTailState();
    tailsRef.current[selectedStream.name] = tail;
    const attempt = detail.activities.find((item) => item.agent === selectedStream.agent)?.attempt ?? 0;
    if (attempt && tail.attempt && attempt !== tail.attempt) resetTail(tail);
    if (attempt) tail.attempt = attempt;
    const fetchTail = async (): Promise<void> => {
      if (tail.done && detail.status !== "running") return;
      const range = tail.started ? `bytes=${tail.offset}-` : `bytes=-${TAIL_WINDOW}`;
      const response = await fetch(`/api/runs/${encodeURIComponent(detail.workflowId)}/artifacts/${encodeURIComponent(selectedStream.name)}`, {
        cache: "no-store",
        headers: { Range: range },
      });
      const text = await response.text();
      applyTail(tail, { status: response.status, contentRange: response.headers.get("Content-Range") ?? "", text });
      setTailVersion((value) => value + 1);
    };
    void fetchTail();
  }, [detail, selectedStream]);

  useEffect(() => {
    const box = streamBoxRef.current;
    if (!box || !selectedStream) return;
    const atBottom = box.scrollHeight - box.scrollTop - box.clientHeight < 40;
    if (atBottom) box.scrollTop = box.scrollHeight;
  }, [tailVersion, selectedStream]);

  const currentTail = selectedStream ? tailsRef.current[selectedStream.name] : null;
  const waiting = detail?.state ? WAITING_PHASES.has(detail.state.Phase) : false;
  const draft = detail ? answerDrafts[detail.runId] ?? "" : "";

  const sendAnswer = async (): Promise<void> => {
    if (!detail || !waiting || !draft.trim()) return;
    const signal = detail.state?.Phase === "waiting_signal" ? detail.state.WaitingSignal : "";
    setAnswerSending(true);
    try {
      const response = await fetch(`/api/runs/${encodeURIComponent(detail.workflowId)}/signal`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ name: signal, payload: draft.trim() }),
      });
      if (!response.ok) throw new Error(await response.text());
      setAnswerDrafts((current) => ({ ...current, [detail.runId]: "" }));
      setAnswerNote(`Signal ${signal || "human-answer"} sent — resuming…`);
    } catch (error) {
      setAnswerNote(`Send failed: ${(error as Error).message}`);
    } finally {
      setAnswerSending(false);
    }
  };

  if (!workflowId) {
    return (
      <main className="page">
        <header className="top">
          <div className="brand">tbot</div>
          <div className="conn">{conn}</div>
        </header>
        <section className="screen">
          <h1>Workflow runs</h1>
          {runs.length === 0 ? (
            <div className="empty">No runs yet — start one with `make run-example`.</div>
          ) : (
            <table>
              <thead>
                <tr>
                  <th>status</th>
                  <th>workflow id</th>
                  <th>run id</th>
                  <th>started</th>
                  <th>closed</th>
                </tr>
              </thead>
              <tbody>
                {runs.map((run) => (
                  <tr key={run.runId}>
                    <td>
                      <StatusPill status={run.status} />
                    </td>
                    <td>
                      <a href={`#/run/${encodeURIComponent(run.workflowId)}`}>{run.workflowId}</a>
                    </td>
                    <td className="mono-wrap">{run.runId}</td>
                    <td>{fmtTime(run.startTime)}</td>
                    <td>{fmtTime(run.closeTime)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </section>
      </main>
    );
  }

  if (!detail) {
    return (
      <main className="page">
        <header className="top">
          <div className="brand">tbot</div>
          <div className="conn">{conn}</div>
        </header>
      </main>
    );
  }

  const detailErrors = errorRows(detail).filter((row) => !dismissedErrors.has(row));
  const activities: ActivityStatus[] = detail.activities ?? [];

  return (
    <main className="page">
      <header className="top">
        <div className="brand">tbot</div>
        <div className="conn">{conn}</div>
      </header>
      <section className="screen">
        <a href="#/" className="back">
          ← runs
        </a>
        <div className="run-head">
          <h1>{detail.workflowId}</h1>
          <StatusPill status={detail.status} />
          <span className="dim">run {detail.runId}</span>
          <span className="dim">started {fmtTime(detail.startTime)}</span>
          <span className="dim">closed {fmtTime(detail.closeTime)}</span>
        </div>
        {detailErrors.map((row) => (
          <div key={row} className="error-strip">
            <span>{row}</span>
            <button onClick={() => setDismissedErrors((current) => new Set(current).add(row))}>dismiss</button>
          </div>
        ))}
        {waiting ? (
          <section className="answer">
            <h2>{detail.state?.Phase === "waiting_signal" ? `Waiting on signal · ${detail.state.WaitingSignal}` : "Agent needs an answer · human-answer"}</h2>
            <textarea
              value={draft}
              onChange={(event) =>
                setAnswerDrafts((current) => ({
                  ...current,
                  [detail.runId]: event.target.value,
                }))
              }
            />
            <button type="button" disabled={answerSending || !draft.trim()} onClick={() => void sendAnswer()}>
              {answerSending ? "Sending…" : "Send signal"}
            </button>
            {answerNote ? <div className="dim">{answerNote}</div> : null}
          </section>
        ) : null}
        <div className="detail-grid">
          <div className="left-stack">
            <GraphPanel detail={detail} />
            {selectedStream ? (
              <section className="panel">
                <h2>
                  live output{" "}
                  <a href={`/api/runs/${encodeURIComponent(detail.workflowId)}/artifacts/${encodeURIComponent(selectedStream.name)}`} target="_blank" rel="noreferrer">
                    raw ↗
                  </a>
                </h2>
                <div className="tabs">
                  {streamCandidates.map((stream) => (
                    <button key={stream.name} className={stream.name === selectedStream.name ? "tab active" : "tab"} onClick={() => setTailPick(stream.agent)}>
                      <span className={`dot ${statusClass(detail.status)}`} />
                      {stream.agent}
                    </button>
                  ))}
                </div>
                <div ref={streamBoxRef} className="tail-box">
                  {!currentTail || currentTail.rows.length === 0 ? (
                    <div className="dim">{currentTail?.missing ? "waiting for output…" : "no output yet"}</div>
                  ) : (
                    currentTail.rows.map((row, index) => (
                      <div key={`${row.tag}-${index}`} className="tail-row">
                        <span className={`tail-tag ${statusClass(row.tag)}`}>{row.tag}</span>
                        <span className="tail-text">{row.text}</span>
                      </div>
                    ))
                  )}
                </div>
              </section>
            ) : null}
          </div>
          <div className="right-rail">
            {detail.state ? (
              <section className="panel">
                <h2>Live state</h2>
                <dl className="kv">
                  <dt>phase</dt>
                  <dd>
                    <StatusPill status={detail.state.Phase} />
                  </dd>
                  <dt>current agent</dt>
                  <dd>{detail.state.CurrentAgent || "—"}</dd>
                  {detail.state.ActiveAgents.length > 0 ? (
                    <>
                      <dt>active branches</dt>
                      <dd>{detail.state.ActiveAgents.join(", ")}</dd>
                    </>
                  ) : null}
                  <dt>loop budget left</dt>
                  <dd>{detail.state.BudgetRemaining}</dd>
                  <dt>cost</dt>
                  <dd>{costText(detail.state)}</dd>
                </dl>
                {activities.map((item) => {
                  const stale = item.lastHeartbeat ? Date.now() - Date.parse(item.lastHeartbeat) > 90000 : false;
                  return (
                    <div className={`activity ${stale ? "stale" : ""}`} key={`${item.agent}-${item.attempt}-${item.lastHeartbeat}`}>
                      <div className="activity-top">
                        <strong>{item.agent || "?"}</strong>
                        <span className={item.attempt > 1 ? "retry-badge" : "attempt-badge"}>attempt {item.attempt || 1}</span>
                      </div>
                      <div className="dim mono-wrap">
                        {item.line || "starting…"} · {item.events} events · {item.elapsedSec}s {stale ? "· no heartbeat >90s" : ""}
                      </div>
                    </div>
                  );
                })}
                <table>
                  <thead>
                    <tr>
                      <th>agent</th>
                      <th>last status</th>
                      <th>inv.</th>
                      <th>retries</th>
                    </tr>
                  </thead>
                  <tbody>
                    {Object.entries(detail.state.Agents ?? {})
                      .sort(([a], [b]) => a.localeCompare(b))
                      .map(([agent, item]) => (
                        <tr key={agent}>
                          <td>{agent}</td>
                          <td>
                            <StatusPill status={item.LastStatus || "—"} />
                          </td>
                          <td>{item.Invocations}</td>
                          <td>{item.ValidationRetries}</td>
                        </tr>
                      ))}
                  </tbody>
                </table>
                {detail.state.Branches.length > 0 ? (
                  <>
                    <h3 className="subhead">Fan-out branches</h3>
                    <BranchTable branches={detail.state.Branches} />
                  </>
                ) : null}
              </section>
            ) : null}
            {detail.result ? (
              <section className="panel">
                <h2>Result</h2>
                <dl className="kv">
                  <dt>outcome</dt>
                  <dd>
                    <StatusPill status={detail.result.Outcome} />
                  </dd>
                  <dt>final agent</dt>
                  <dd>{detail.result.FinalAgent || "—"}</dd>
                  <dt>final status</dt>
                  <dd>{detail.result.FinalStatus || "—"}</dd>
                  <dt>cost</dt>
                  <dd>{costText(detail.result)}</dd>
                </dl>
                {detail.result.Message ? <pre className="mono-wrap">{detail.result.Message}</pre> : null}
                {detail.result.Branches.length > 0 ? (
                  <>
                    <h3 className="subhead">Fan-out branches</h3>
                    <BranchTable branches={detail.result.Branches} />
                  </>
                ) : null}
                {detail.result.Artifacts.map((artifact) => (
                  <div key={`${artifact.type}:${artifact.ref}`} className="dim mono-wrap">
                    {artifact.type} · {artifact.ref}
                  </div>
                ))}
              </section>
            ) : null}
            {detail.artifacts.length > 0 ? (
              <section className="panel">
                <h2>Artifacts on disk</h2>
                {detail.artifacts.map((file: ArtifactFile) => (
                  <div key={file.name} className="mono-wrap">
                    <a href={`/api/runs/${encodeURIComponent(detail.workflowId)}/artifacts/${encodeURIComponent(file.name)}`} target="_blank" rel="noreferrer">
                      {file.name}
                    </a>{" "}
                    <span className="dim">
                      {file.size} B · {fmtTime(file.modTime)}
                    </span>
                  </div>
                ))}
              </section>
            ) : null}
          </div>
        </div>
      </section>
    </main>
  );
}

export default App;
