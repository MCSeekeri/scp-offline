#!/usr/bin/env python3
"""Tests for scripts/pack_spool.py spool validation (no libzim required).

Run: python3 -m unittest scripts.test_pack_spool  (from repo root)
 or: python3 scripts/test_pack_spool.py
"""
from __future__ import annotations

import json
import os
import pathlib
import sys
import tempfile
import unittest

sys.path.insert(0, str(pathlib.Path(__file__).parent))

import pack_spool  # noqa: E402


def make_spool(root: pathlib.Path, *, pack: bytes = b"hello world!",
               manifest_overrides=None, entry_lines=None) -> pathlib.Path:
    spool = root / "spool"
    spool.mkdir(parents=True)
    manifest = {
        "format": 2,
        "blob_file": "blobs.pack",
        "name": "test",
        "title": "Test",
        "main_path": "index.html",
    }
    if manifest_overrides:
        manifest.update(manifest_overrides)
        for key in [k for k, v in manifest_overrides.items() if v is ...]:
            manifest.pop(key, None)
    (spool / "manifest.json").write_text(json.dumps(manifest), encoding="utf-8")
    (spool / "blobs.pack").write_bytes(pack)
    if entry_lines is None:
        entry_lines = [
            # Two items sharing one offset (deduplicated content) ...
            {"kind": "item", "path": "a.html", "title": "A",
             "mimetype": "text/html", "front": True, "size": 5,
             "sha256": "a" * 64, "blob_offset": 0},
            {"kind": "item", "path": "b.html", "size": 5,
             "sha256": "a" * 64, "blob_offset": 0},
            # ... and one at its own offset, plus a redirect.
            {"kind": "item", "path": "c.txt", "size": 6,
             "sha256": "b" * 64, "blob_offset": 6},
            {"kind": "redirect", "path": "old.html", "target": "a.html"},
        ]
    (spool / "entries.jsonl").write_text(
        "".join(json.dumps(e) + "\n" for e in entry_lines), encoding="utf-8")
    return spool


class LoadAndValidateTest(unittest.TestCase):
    def test_valid_spool_shared_and_own_offsets(self):
        with tempfile.TemporaryDirectory() as td:
            spool = make_spool(pathlib.Path(td))
            _manifest, items, redirects, pack_path = pack_spool.load_and_validate(spool)
            self.assertEqual(len(items), 3)
            self.assertEqual(items[0][:6], ("a.html", "A", "text/html", True, 0, 5))
            self.assertEqual(items[1][4:6], (0, 5))  # shared offset
            self.assertEqual(items[2][4:6], (6, 6))
            self.assertEqual(redirects, [("old.html", "a.html")])
            self.assertEqual(
                pack_spool.read_pack_range(pack_path, items[0][4], items[0][5]), b"hello")
            self.assertEqual(
                pack_spool.read_pack_range(pack_path, items[2][4], items[2][5]), b"world!")

    def test_zero_size_item_reads_empty(self):
        with tempfile.TemporaryDirectory() as td:
            spool = make_spool(
                pathlib.Path(td), pack=b"",
                entry_lines=[{"kind": "item", "path": "empty", "size": 0,
                              "sha256": "c" * 64, "blob_offset": 0}])
            _m, items, _r, pack_path = pack_spool.load_and_validate(spool)
            self.assertEqual(pack_spool.read_pack_range(pack_path, 0, 0), b"")

    def test_out_of_bounds_rejected(self):
        with tempfile.TemporaryDirectory() as td:
            spool = make_spool(
                pathlib.Path(td), pack=b"abc",
                entry_lines=[{"kind": "item", "path": "x", "size": 4,
                              "sha256": "d" * 64, "blob_offset": 0}])
            with self.assertRaisesRegex(pack_spool.SpoolError, "out of bounds"):
                pack_spool.load_and_validate(spool)

    def test_negative_offset_rejected(self):
        with tempfile.TemporaryDirectory() as td:
            spool = make_spool(
                pathlib.Path(td),
                entry_lines=[{"kind": "item", "path": "x", "size": 1,
                              "sha256": "d" * 64, "blob_offset": -1}])
            with self.assertRaises(pack_spool.SpoolError):
                pack_spool.load_and_validate(spool)

    def test_missing_offset_rejected(self):
        with tempfile.TemporaryDirectory() as td:
            spool = make_spool(
                pathlib.Path(td),
                entry_lines=[{"kind": "item", "path": "x", "size": 1,
                              "sha256": "d" * 64}])
            with self.assertRaisesRegex(pack_spool.SpoolError, "blob_offset"):
                pack_spool.load_and_validate(spool)

    def test_wrong_format_rejected(self):
        with tempfile.TemporaryDirectory() as td:
            spool = make_spool(pathlib.Path(td), manifest_overrides={"format": 1})
            with self.assertRaisesRegex(pack_spool.SpoolError, "format"):
                pack_spool.load_and_validate(spool)

    def test_missing_blob_file_rejected(self):
        with tempfile.TemporaryDirectory() as td:
            spool = make_spool(pathlib.Path(td), manifest_overrides={"blob_file": ...})
            with self.assertRaisesRegex(pack_spool.SpoolError, "blob_file"):
                pack_spool.load_and_validate(spool)

    def test_duplicate_path_rejected(self):
        with tempfile.TemporaryDirectory() as td:
            line = {"kind": "item", "path": "dup", "size": 1,
                    "sha256": "e" * 64, "blob_offset": 0}
            spool = make_spool(pathlib.Path(td), entry_lines=[line, dict(line)])
            with self.assertRaisesRegex(pack_spool.SpoolError, "duplicate path"):
                pack_spool.load_and_validate(spool)

    def test_unknown_kind_rejected(self):
        with tempfile.TemporaryDirectory() as td:
            spool = make_spool(pathlib.Path(td),
                               entry_lines=[{"kind": "mystery", "path": "x"}])
            with self.assertRaisesRegex(pack_spool.SpoolError, "unknown entry kind"):
                pack_spool.load_and_validate(spool)

    def test_invalid_entry_path_rejected(self):
        bad = "a\x00b"
        with tempfile.TemporaryDirectory() as td:
            line = {"kind": "item", "path": bad, "size": 1,
                    "sha256": "e" * 64, "blob_offset": 0}
            spool = make_spool(pathlib.Path(td), entry_lines=[line])
            with self.assertRaisesRegex(pack_spool.SpoolError, "invalid ZIM path"):
                pack_spool.load_and_validate(spool)

    def test_duplicate_redirect_path_rejected(self):
        with tempfile.TemporaryDirectory() as td:
            lines = [
                {"kind": "item", "path": "a", "size": 1,
                 "sha256": "e" * 64, "blob_offset": 0},
                {"kind": "redirect", "path": "a", "target": "b"},
            ]
            spool = make_spool(pathlib.Path(td), entry_lines=lines)
            with self.assertRaisesRegex(pack_spool.SpoolError, "duplicate path"):
                pack_spool.load_and_validate(spool)

    def test_read_at_short_file(self):
        with tempfile.TemporaryDirectory() as td:
            p = pathlib.Path(td) / "pack"
            p.write_bytes(b"abc")
            fd = os.open(p, os.O_RDONLY)
            try:
                with self.assertRaises(pack_spool.SpoolError):
                    pack_spool.read_at(fd, 0, 99)
            finally:
                os.close(fd)


if __name__ == "__main__":
    unittest.main()
