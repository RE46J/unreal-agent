# Local storage for finished child Sessions

English | [日本語](ja/settled-child-archive.md)

A finished child can leave the active list while its original history stays available. Use `record find` and `record show` from a Session shell for [evidence](context-3layer.md). Automatic local archiving keeps the record on the same system. For external storage and recovery, see [encrypted export](cold-archive.md).

## Eligibility

The Host checks that the operation has ended, the latest report reached the parent, no question or approval remains unanswered, and the child’s writer lease is free. A terminal status alone cannot establish delivery. A parent’s message counts as delivered when the child has its receipt. The Host rechecks after changes, at startup and when a writer is still draining. It does not expire records by age.

## Layout and recovery

For a live directory named `sessions/`, its sibling `sessions-archive/` contains an `index/<child-id>.json` entry per archived child and records under `<parent-id>/<child-id>/`. Keep both directories together when moving or inspecting an offline copy. The archive can contain gzip records, attachments, operation output and usage summaries.

Under the layout lock and child writer lease the store publishes a pending entry, moves the lock and associated directories, moves the record last, then publishes the index. A pending entry lets readers find the record while the move finishes. The Host can resume pending moves on startup.

Continuing a locally archived child keeps its identity. The latest attempt updates the archive status and rework counter once its report arrives. An externally released child needs [recall](cold-archive.md) before its history can be used again.

## Verification

Check report delivery, open approvals, writer exclusion, recovery at each rename and matching history and usage before and after archiving. [Earlier reader survey and startup measurements](https://github.com/TomyFovos/unreal-agent/blob/19cf5468c70d63188bbb064242377eb31a2a62b1/docs/settled-child-archive.md) document the original implementation.
