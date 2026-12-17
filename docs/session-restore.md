# Session recovery

English | [日本語](ja/session-restore.md)

Press Ctrl+D to detach. From any folder run `unreal NAME` to reconnect to a named Session in the common kit. Use `/resume` for a stopped Session. See [usage](usage.md) and [troubleshooting](troubleshooting.md).

## Reopening a Session

The source of truth is `<session-id>.session.jsonl`. A context rebuild still leaves public replies, usage reports, operation states and receipts in this append-only log. History, copy and export use the original records.

The Host holding the writer lease saves a `<session-id>.restore-checkpoint` with the store’s write head and positions of committed items and latest operation states. It syncs and renames a temporary file every 1,024 records and before releasing the lease. The log remains authoritative if saving the checkpoint fails.

On open, Unreal validates the version, Session ID, byte boundaries and checksums of the checkpoint and covered prefix. With a valid checkpoint it reads the indexed data and replays committed changes beyond that prefix. A missing or invalid checkpoint leads to replay from the start. A committed append survives an interruption before the checkpoint refresh.

The coordinator reconstructs model inputs with the current Registry, Translator and Context Engine, including peer inputs and failed turns. It reconnects children using the recorded history. The workspace’s saved permission mode applies on resume, and children follow their parent. See [permissions](permissions.md) and [local child storage](settled-child-archive.md).

## Verification

Compare the write head, items and final operation states after full replay and checkpoint recovery. Cover invalid versions, corruption, interrupted writes, changed prefixes, failed checkpoint saves and a crash after appending. [Earlier synthetic benchmarks and test notes](https://github.com/TomyFovos/unreal-agent/blob/19cf5468c70d63188bbb064242377eb31a2a62b1/docs/session-restore.md) are historical measurements.
