import type { ActivityStatus, RunDetail } from "../api/types";
import { ArtifactList } from "./ArtifactList";
import { LiveState } from "./LiveState";
import { ResultPanel } from "./ResultPanel";
import "../styles/panels.css";

// The right rail. It swaps the live-state block for the result block: the
// server only queries GetState on a running workflow and only reads RunResult
// off a closed one, so exactly one of `state` / `result` is non-null in
// practice and the same rail slot carries whichever exists.

export type RailProps = {
  detail: RunDetail;
};

export function Rail({ detail }: RailProps) {
  const activities: ActivityStatus[] = detail.activities ?? [];
  return (
    <div className="right-rail">
      {detail.state ? <LiveState state={detail.state} activities={activities} /> : null}
      {detail.result ? <ResultPanel result={detail.result} /> : null}
      {detail.artifacts.length > 0 ? (
        <ArtifactList workflowId={detail.workflowId} files={detail.artifacts} closed={detail.status !== "running"} />
      ) : null}
    </div>
  );
}
