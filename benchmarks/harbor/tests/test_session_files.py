import gzip
import json
import subprocess
import sys
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory

from harness_harbor.product import load_session
from harness_harbor.session_files import session_paths


class SessionFilesTests(unittest.TestCase):
    def test_live_archived_and_pending_records_are_each_resolved_once(self):
        with TemporaryDirectory() as temporary:
            directory = Path(temporary) / "sessions"
            archive = Path(temporary) / "sessions-archive"
            directory.mkdir()
            (directory / "main.session.jsonl").write_text("main")
            expected = {"main": directory / "main.session.jsonl"}
            for child, kind, moved in (
                ("finished", "index", True),
                ("pending-live", "pending", False),
                ("pending-moved", "pending", True),
            ):
                index = archive / kind / f"{child}.json"
                index.parent.mkdir(parents=True, exist_ok=True)
                index.write_text(json.dumps({"child_id": child, "parent_id": "main"}))
                path = (
                    archive / "main" / child / f"{child}.session.jsonl"
                    if moved
                    else directory / f"{child}.session.jsonl"
                )
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text(child)
                expected[child] = path
            self.assertEqual(session_paths(directory), expected)
            self.assertEqual(
                sorted(path.read_text() for path in session_paths(directory).values()),
                ["finished", "main", "pending-live", "pending-moved"],
            )

    def test_gzip_child_read_and_sanitized_export(self):
        with TemporaryDirectory() as temporary:
            state = Path(temporary)
            directory = state / "sessions"
            directory.mkdir()
            archive = state / "sessions-archive"
            index = archive / "index/worker.json"
            index.parent.mkdir(parents=True)
            index.write_text(json.dumps({"parent_id": "main", "child_id": "worker"}))
            plain = archive / "main/worker/worker.session.jsonl"
            plain.parent.mkdir(parents=True)
            packed = plain.with_suffix(".jsonl.gz")
            key = state / "test.key"
            key.write_text("fixture-private-value")
            key.chmod(0o600)
            # The store can split JSONL across several gzip members.
            item = {"Kind": "input", "Data": {"text": key.read_text(), "Auth": "x"}}
            line = json.dumps({"type": "item", "data": {"Item": item}}).encode() + b"\n"
            packed.write_bytes(gzip.compress(line[:15]) + gzip.compress(line[15:]))
            paths = session_paths(directory)
            self.assertEqual(paths, {"worker": packed})
            self.assertEqual(load_session(paths["worker"])[0], [item])

            host = state / "host"
            host.write_text("#!/bin/sh\nexit 0\n")
            host.chmod(0o700)
            logs = state / "logs"
            request = state / "launch.json"
            request.write_text(
                json.dumps(
                    {
                        "state": str(state),
                        "session": "main",
                        "logs": str(logs),
                        "keys": {"openai": str(key)},
                        "environment": {},
                        "binary": str(host),
                        "bin": str(state),
                    }
                )
            )
            launch = (
                Path(__file__).resolve().parents[1] / "src/harness_harbor/launch.py"
            )
            subprocess.run([sys.executable, launch, request], check=True)
            exported = logs / "sessions"
            self.assertEqual(list(exported.iterdir()), [exported / plain.name])
            self.assertEqual(
                load_session(exported / plain.name)[0],
                [{"Kind": "input", "Data": {"text": "[redacted]"}}],
            )
            # A resumed child may still have both files during recovery.
            plain.write_bytes(line)
            self.assertEqual(session_paths(directory), {"worker": plain})
            live = directory / plain.name
            live.write_bytes(line)
            self.assertEqual(session_paths(directory), {"worker": live})

    def test_no_archive_preserves_flat_session_collection(self):
        with TemporaryDirectory() as temporary:
            directory = Path(temporary)
            path = directory / "child.session.jsonl"
            path.write_text("child")
            self.assertEqual(session_paths(directory), {"child": path})
