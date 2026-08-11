import type { ArtifactFile } from "../api/types";
import "../styles/panels.css";

// The artifacts-on-disk list for a run: name left (as a link), size · mtime
// right, dashed hairline separators between rows.
//
// A file name is agent-influenced input: it renders as a plain text node, and
// the one attribute built from it is the raw-link href, via
// encodeURIComponent.

export type ArtifactListProps = {
  workflowId: string;
  files: ArtifactFile[];
  // Gates the "· HH:MM" suffix: the mtime is only interesting once a file is
  // done being written, so it's shown for closed runs only (a still-running
  // run keeps growing the same stream file every poll).
  closed: boolean;
};

// Short local HH:MM — deliberately not lib/format.ts's fmtTime, which stamps
// the full UTC "YYYY-MM-DD HH:MM:SS UTC" form used elsewhere in the app.
function fmtClock(value: string): string {
  const date = new Date(value);
  return `${String(date.getHours()).padStart(2, "0")}:${String(date.getMinutes()).padStart(2, "0")}`;
}

export function ArtifactList({ workflowId, files, closed }: ArtifactListProps) {
  return (
    <section className="panel">
      <h2>Artifacts on disk</h2>
      <div className="artifact-list">
        {files.map((file) => (
          <a
            key={file.name}
            className="artifact-row"
            href={`/api/runs/${encodeURIComponent(workflowId)}/artifacts/${encodeURIComponent(file.name)}`}
            target="_blank"
            rel="noreferrer"
          >
            <span className="mono-wrap">{file.name}</span>
            <span className="artifact-meta">
              {Math.round(file.size / 1024)} KB{closed ? ` · ${fmtClock(file.modTime)}` : ""}
            </span>
          </a>
        ))}
      </div>
    </section>
  );
}
