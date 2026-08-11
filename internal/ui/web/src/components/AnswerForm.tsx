import "../styles/panels.css";

// The answer panel shown while a run is parked on waiting_human /
// waiting_signal.
//
// The draft is NOT local state: App.tsx keeps it keyed by run id so it
// survives every 2s poll (and a route change back and forth). This component
// only renders the draft and reports edits.

export type AnswerFormProps = {
  phase: string;
  waitingSignal: string;
  draft: string;
  onDraftChange: (value: string) => void;
  sending: boolean;
  note: string;
  onSend: () => void;
};

export function AnswerForm({ phase, waitingSignal, draft, onDraftChange, sending, note, onSend }: AnswerFormProps) {
  return (
    <section className="answer">
      <h2>{phase === "waiting_signal" ? `Waiting on signal · ${waitingSignal}` : "Agent needs an answer · human-answer"}</h2>
      <textarea value={draft} onChange={(event) => onDraftChange(event.target.value)} />
      <button type="button" disabled={sending || !draft.trim()} onClick={() => onSend()}>
        {sending ? "Sending…" : "Send signal"}
      </button>
      {note ? <div className="dim">{note}</div> : null}
    </section>
  );
}
