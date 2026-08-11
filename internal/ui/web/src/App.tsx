import { useEffect, useMemo, useRef, useState } from "react";
import type { RunDetail, RunSummary } from "./api/types";
import { applyTail, createTailState, syncTailAttempt, type TailState } from "./lib/tail";
import { normalizeDetail } from "./lib/normalize";
import { streamFiles } from "./lib/streams";
import { AnswerForm } from "./components/AnswerForm";
import { GraphPanel } from "./components/Graph";
import { LiveOutput } from "./components/LiveOutput";
import { Rail } from "./components/Rail";
import { RunHeader } from "./components/RunHeader";
import { RunList } from "./components/RunList";
import { TopBar } from "./components/TopBar";
import "./styles/chrome.css";

// App owns three things and nothing else: hash routing, the 2s poll (run list,
// run detail, and the Range tail for the selected stream), and composition.
// Every panel lives in components/; every pure helper in lib/.
//
// State that must survive a poll is held here on purpose: the answer draft
// (keyed by run id), the selected output tab, and the tail box's scroll
// container ref. A re-render from the poll must not reset any of them.

const POLL_MS = 2000;
const TAIL_WINDOW = 65536;
const WAITING_PHASES = new Set(["waiting_human", "waiting_signal"]);

function routeWorkflowId(): string | null {
  const matched = window.location.hash.match(/^#\/run\/(.+)$/);
  return matched ? decodeURIComponent(matched[1]) : null;
}

function errorRows(detail: RunDetail): string[] {
  return [detail.stateError, detail.resultError, detail.graphError, detail.activitiesError].filter((row): row is string => Boolean(row));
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
          const value = normalizeDetail((await response.json()) as RunDetail);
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
    syncTailAttempt(tail, attempt);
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
        <TopBar conn={conn} pollMs={POLL_MS} view="runs" />
        <RunList runs={runs} />
      </main>
    );
  }

  if (!detail) {
    return (
      <main className="page">
        <TopBar conn={conn} pollMs={POLL_MS} view="detail" />
      </main>
    );
  }

  const detailErrors = errorRows(detail).filter((row) => !dismissedErrors.has(row));

  return (
    <main className="page">
      <TopBar conn={conn} pollMs={POLL_MS} view="detail" />
      <section className="screen">
        <RunHeader run={detail} />
        {detailErrors.map((row) => (
          <div key={row} className="error-strip">
            <span>{row}</span>
            <button onClick={() => setDismissedErrors((current) => new Set(current).add(row))}>dismiss</button>
          </div>
        ))}
        {waiting ? (
          <AnswerForm
            phase={detail.state?.Phase ?? ""}
            waitingSignal={detail.state?.WaitingSignal ?? ""}
            draft={draft}
            onDraftChange={(value) =>
              setAnswerDrafts((current) => ({
                ...current,
                [detail.runId]: value,
              }))
            }
            sending={answerSending}
            note={answerNote}
            onSend={() => void sendAnswer()}
          />
        ) : null}
        <div className="detail-grid">
          <div className="left-stack">
            <GraphPanel detail={detail} />
            {selectedStream ? (
              <LiveOutput
                workflowId={detail.workflowId}
                status={detail.status}
                phase={detail.state?.Phase ?? ""}
                streams={streamCandidates}
                selected={selectedStream}
                onSelect={(agent) => setTailPick(agent)}
                tail={currentTail}
                boxRef={streamBoxRef}
              />
            ) : null}
          </div>
          <Rail detail={detail} />
        </div>
      </section>
    </main>
  );
}

export default App;
