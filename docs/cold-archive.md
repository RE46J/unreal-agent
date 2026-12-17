# Store infrequently used child records externally

English | [日本語](ja/cold-archive.md)

A finished child in the [local archive](settled-child-archive.md) can be exported while its parent runs. Each export covers one original JSONL or gzip record. Attachments, saved outputs, the index and analysis summaries stay local. Active children, pending moves and records with a writer are ineligible.

A separate process such as a desktop sync client handles upload and independent download. Check your storage policy and back up the key separately from the transfer directory. GnuPG uses the first line of the key file as the symmetric passphrase. Keep that key for recovery.

## 1. List candidates

Set `S` to the sessions directory, `KEY` to the key file and `READY` to the existing transfer directory. Set `CHILD` to the archived child’s ID from the listing. The examples use the kit’s `unreal-agent`.

```bash
unreal-agent archive list --sessions "$S" --older-than 720h
```

This lists records at least 30 days past their last change, end, archival and last recorded access. Successful child `RecordShow` reads and recalls record the last access. Searches and analysis scans leave it unchanged. If access is unknown, the other three dates apply. Use `--parent NAME` to filter by parent. Without an age filter the JSON Lines list also includes externally stored children.

## 2. Export one child

```bash
unreal-agent archive export --sessions "$S" --child "$CHILD" --key-file "$KEY" --storage "$READY"
```

Use the reported SHA-256 as the transfer ID. `<SHA256>.zip` contains only encrypted `sealed.gpg`. Export verifies decryption and the original record hash before updating the index. Existing ZIPs stay intact. Check the size against your transfer limit.

## 3. Verify an independent download before releasing space

Upload the ZIP, download a fresh copy from cloud storage and set `INCOMING` to that file. A local sync folder or the original transfer file cannot establish cloud durability. `--cloud-verified` is your confirmation of the download source. Unreal does not call the cloud API.

```bash
unreal-agent archive release --sessions "$S" --child "$CHILD" --key-file "$KEY" --returned "$INCOMING" --cloud-verified
```

Release rechecks both hashes, the original and writer ownership. Only a successful release removes the local source record. The index keeps the ZIP hash and recovery information. Retain the ZIP and key. If the source has changed, export it again.

## 4. Restore a record

```bash
unreal-agent archive list --sessions "$S"
unreal-agent archive recall --sessions "$S" --child "$CHILD" --key-file "$KEY" --from "$INCOMING"
```

`--from` accepts the downloaded ZIP or a directory of SHA-256-named ZIPs. Recall verifies it and restores the original location without overwriting a record. Existing L3 references and resume procedures work again. Until recall, `RecordShow` identifies the required ZIP, `RecordFind` reports the count and first skipped branch in `archive_notice`, and usage totals may be partial if a summary is unavailable.
