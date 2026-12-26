#!/usr/bin/env python3
"""Tests for scripts/pack_spool.py spool validation (no libzim required).

Run: python3 -m unittest scripts.test_pack_spool  (from repo root)
 or: python3 scripts/test_pack_spool.py
"""
from __future__ import annotations

import contextlib
import io
import json
import os
import pathlib
import sys
import tempfile
import unittest
from unittest import mock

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


def make_item(path, mimetype, sha="a" * 64, size=5, offset=0, title=None, front=False):
    # (path, title|None, mimetype, front, blob_offset, size, sha256)
    return (path, title, mimetype, front, offset, size, sha)


class ClusterSizeTest(unittest.TestCase):
    def test_suffixes_and_plain_bytes(self):
        cases = {
            "65536": 64 * 1024,
            "64K": 64 * 1024,
            "64k": 64 * 1024,
            "8M": 8 * 1024 * 1024,
            " 16m ": 16 * 1024 * 1024,
            "8MB": 8 * 1024 * 1024,
            "8MiB": 8 * 1024 * 1024,
            # 1G is valid syntax but exceeds the 256MiB cap; see rejects below.
            "256M": 256 * 1024 * 1024,
        }
        for text, expected in cases.items():
            with self.subTest(text=text):
                self.assertEqual(pack_spool.parse_cluster_size(text), expected)
        self.assertEqual(pack_spool.parse_cluster_size(8 * 1024 * 1024), 8 * 1024 * 1024)

    def test_default_is_8m(self):
        self.assertEqual(pack_spool.DEFAULT_CLUSTER_SIZE, 8 * 1024 * 1024)

    def test_rejects_out_of_range_and_malformed(self):
        for bad in ("", "8X", "M", "-8M", "1.5M", "0", "1", "63K",
                    "1G", "257M", "999999999999999999999G", None, True, 12.5):
            with self.subTest(bad=bad):
                with self.assertRaises(ValueError):
                    pack_spool.parse_cluster_size(bad)

    def test_main_invalid_cluster_returns_2(self):
        # Rejected before the spool is even loaded (and before any libzim
        # import), so a nonexistent spool path must not mask the error.
        argv = ["pack_spool.py", "/nonexistent-spool", "/tmp/out",
                "--cluster-size", "8X"]
        stderr = io.StringIO()
        with mock.patch.object(sys, "argv", argv), contextlib.redirect_stderr(stderr):
            self.assertEqual(pack_spool.main(), 2)
        self.assertIn("--cluster-size", stderr.getvalue())


class ShouldCompressTest(unittest.TestCase):
    def test_compressible_types(self):
        for mime in ("text/html", "text/css", "text/javascript", "text/plain",
                     "text/plain; charset=utf-8", "application/json",
                     "application/vnd.api+json", "application/xml",
                     "application/xhtml+xml", "application/atom+xml",
                     "application/javascript", "application/x-javascript",
                     "image/svg+xml", "TEXT/HTML"):
            with self.subTest(mime=mime):
                self.assertTrue(pack_spool.should_compress(mime))

    def test_already_compressed_types(self):
        for mime in ("image/png", "image/jpeg", "image/webp", "image/avif",
                     "image/gif", "image/bmp", "audio/mpeg", "audio/ogg",
                     "video/mp4", "video/webm", "font/woff2", "font/woff",
                     "application/font-woff2", "application/font-woff",
                     "application/pdf", "application/zip", "application/gzip",
                     "application/x-gzip", "application/x-7z-compressed",
                     "application/x-rar-compressed", "application/wasm",
                     "application/zstd"):
            with self.subTest(mime=mime):
                self.assertFalse(pack_spool.should_compress(mime))

    def test_uncompressed_fonts_are_compressed(self):
        for mime in ("font/ttf", "font/otf", "font/opentype", "font/sfnt",
                     "application/x-font-ttf", "application/x-font-otf",
                     "application/font-sfnt", "application/vnd.ms-fontobject"):
            with self.subTest(mime=mime):
                self.assertTrue(pack_spool.should_compress(mime))

    def test_unknown_is_conservative_unless_extension_is_text(self):
        self.assertFalse(pack_spool.should_compress("application/octet-stream"))
        self.assertFalse(pack_spool.should_compress("application/x-weird"))
        self.assertFalse(pack_spool.should_compress(""))
        self.assertFalse(pack_spool.should_compress(None))
        self.assertTrue(pack_spool.should_compress("application/octet-stream", "page.html"))
        self.assertTrue(pack_spool.should_compress("application/octet-stream", "data.json?v=2"))
        self.assertFalse(pack_spool.should_compress("application/octet-stream", "pic.png"))
        # A declared binary type is not rescued by a text-looking name.
        self.assertFalse(pack_spool.should_compress("application/zip", "page.html"))


class SortItemsTest(unittest.TestCase):
    def test_compressible_first_then_mimetype_then_path(self):
        items = [
            make_item("z.png", "image/png"),
            make_item("b.html", "text/html"),
            make_item("clip.mp4", "video/mp4"),
            make_item("a.html", "text/html"),
            make_item("style.css", "text/css"),
            make_item("a.png", "image/png"),
            make_item("notes.txt", "text/plain"),
        ]
        expected = ["style.css", "a.html", "b.html", "notes.txt",
                    "a.png", "z.png", "clip.mp4"]
        self.assertEqual([i[0] for i in pack_spool.sort_items_for_packing(items)], expected)
        # Deterministic regardless of input order, and input is not mutated.
        self.assertEqual(
            [i[0] for i in pack_spool.sort_items_for_packing(list(reversed(items)))],
            expected)
        self.assertEqual(items[0][0], "z.png")

    def test_load_and_validate_keeps_file_order(self):
        with tempfile.TemporaryDirectory() as td:
            spool = make_spool(pathlib.Path(td), pack=b"12345", entry_lines=[
                {"kind": "item", "path": "z.png", "mimetype": "image/png",
                 "size": 5, "sha256": "a" * 64, "blob_offset": 0},
                {"kind": "item", "path": "a.html", "mimetype": "text/html",
                 "size": 5, "sha256": "b" * 64, "blob_offset": 0},
            ])
            _m, items, _r, _p = pack_spool.load_and_validate(spool)
            self.assertEqual([i[0] for i in items], ["z.png", "a.html"])
            self.assertEqual(
                [i[0] for i in pack_spool.sort_items_for_packing(items)],
                ["a.html", "z.png"])


class MediaDedupTest(unittest.TestCase):
    def test_exact_duplicate_media_becomes_redirect_to_first(self):
        items = [
            make_item("b.png", "image/png"),
            make_item("a.png", "image/png"),
            make_item("c.png", "image/png"),
            make_item("song.mp3", "audio/mpeg", sha="d" * 64),
            make_item("song2.mp3", "audio/mpeg", sha="d" * 64),
            make_item("f.woff2", "font/woff2", sha="e" * 64),
            make_item("f2.woff2", "font/woff2", sha="e" * 64),
        ]
        kept, extra = pack_spool.plan_pack_items(items)
        self.assertEqual([i[0] for i in kept], ["song.mp3", "f.woff2", "a.png"])
        self.assertEqual(sorted(extra), sorted([
            ("b.png", "a.png"), ("c.png", "a.png"),  # third dup -> canonical, not b.png
            ("song2.mp3", "song.mp3"), ("f2.woff2", "f.woff2"),
        ]))
        # Every redirect target is a kept entry; paths are not repeated.
        kept_paths = {i[0] for i in kept}
        self.assertTrue(all(target in kept_paths for _p, target in extra))
        self.assertEqual(len({p for p, _t in extra}), len(extra))

    def test_generic_font_mime_exact_duplicate_is_deduped(self):
        items = [
            make_item("a.woff2", "application/octet-stream", sha="f" * 64),
            make_item("b.woff2", "application/octet-stream", sha="f" * 64),
        ]
        kept, extra = pack_spool.plan_pack_items(items)
        self.assertEqual([i[0] for i in kept], ["a.woff2"])
        self.assertEqual(extra, [("b.woff2", "a.woff2")])

    def test_non_media_and_size_mismatch_are_not_deduped(self):
        items = [
            make_item("a.html", "text/html"),
            make_item("b.html", "text/html"),  # same sha/size, but text
            make_item("x.png", "image/png", size=5),
            make_item("y.png", "image/png", size=6),  # same sha, diff size
        ]
        kept, extra = pack_spool.plan_pack_items(items)
        self.assertEqual(len(kept), 4)
        self.assertEqual(extra, [])

    def test_dedup_disabled_keeps_everything(self):
        items = [make_item("a.png", "image/png"), make_item("b.png", "image/png")]
        kept, extra = pack_spool.plan_pack_items(items, dedup_enabled=False)
        self.assertEqual(len(kept), 2)
        self.assertEqual(extra, [])

    def test_near_duplicate_by_fake_fingerprint(self):
        base_hash = 0b10101010
        fingerprints = {
            "a.png": ((10, 10), base_hash),
            "b.png": ((10, 10), base_hash ^ 0b1),        # Hamming 1 -> dup
            "c.png": ((10, 10), base_hash ^ 0b11),       # Hamming 2 -> kept
            "d.png": ((20, 20), base_hash),              # same aspect, larger -> canonical
            "e.png": None,                               # undecodable -> kept
            "f.png": ((20, 10), base_hash),              # different aspect -> kept
        }
        items = [make_item(p, "image/png", sha=str(i) * 64)
                 for i, p in enumerate(sorted(fingerprints))]
        kept, extra = pack_spool.plan_pack_items(
            items, fingerprint_for=lambda item: fingerprints[item[0]])
        self.assertEqual(extra, [("a.png", "d.png"), ("b.png", "d.png")])
        self.assertEqual([i[0] for i in kept], ["c.png", "d.png", "e.png", "f.png"])

    def test_exact_duplicate_targets_resolve_to_perceptual_canonical(self):
        base_hash = 0b01010101
        fingerprints = {
            "a.png": ((10, 10), base_hash),   # exact rep, smaller near-dup
            "b.png": ((10, 10), base_hash),   # exact dup of a
            "c.png": ((40, 40), base_hash),   # larger canonical, different sha
        }
        items = [
            make_item("a.png", "image/png", sha="a" * 64, size=100),
            make_item("b.png", "image/png", sha="a" * 64, size=100),
            make_item("c.png", "image/png", sha="c" * 64, size=400),
        ]
        kept, extra = pack_spool.plan_pack_items(
            items, fingerprint_for=lambda item: fingerprints[item[0]])
        self.assertEqual([i[0] for i in kept], ["c.png"])
        self.assertEqual(extra, [("a.png", "c.png"), ("b.png", "c.png")])

    def test_filter_excluded_attachments_uses_mime_and_magic(self):
        with tempfile.TemporaryDirectory() as td:
            root = pathlib.Path(td)
            chunks = [
                ("mime_archive.txt", "application/zip", b"notzip"),
                ("suffix_but_png.zip", "image/png", b"\x89PNG\r\n\x1a\n1234"),
                ("mystery_rar.bin", "application/octet-stream", b"Rar!\x1a\x07\x01\x00xxxx"),
                ("mystery_exe.dat", "application/octet-stream", b"MZ\x90\x00xxxx"),
                ("generic_pdf.bin", "application/octet-stream", b"%PDF-1.7\nbody"),
                ("real.pdf", "application/pdf", b"%PDF-1.7\nmore"),
            ]
            blob = b""
            items = []
            offsets = {}
            for i, (path, mime, data) in enumerate(chunks):
                offsets[path] = (len(blob), len(data))
                blob += data
                items.append((path, None, mime, False, len(blob) - len(data),
                              len(data), f"{i:064x}"))
            pack_path = root / "blobs.pack"
            pack_path.write_bytes(blob)
            redirects = [("old_archive", "mime_archive.txt"),
                         ("keep_link", "suffix_but_png.zip")]
            kept, new_redirects, count, byte_count, pdf_keys = (
                pack_spool.filter_excluded_attachments(items, redirects, pack_path))
            self.assertEqual([i[0] for i in kept],
                             ["suffix_but_png.zip", "generic_pdf.bin", "real.pdf"])
            self.assertEqual(count, 3)
            self.assertEqual(byte_count, len(chunks[0][2]) + len(chunks[2][2]) + len(chunks[3][2]))
            self.assertEqual(new_redirects, [("keep_link", "suffix_but_png.zip")])
            self.assertEqual(pdf_keys, {offsets["generic_pdf.bin"], offsets["real.pdf"]})

    def test_attachment_sniffing_and_pdf_helper_rejections(self):
        self.assertEqual(pack_spool.sniff_attachment_kind(b"Rar!\x1a\x07xxxx"), "rar")
        self.assertEqual(pack_spool.sniff_attachment_kind(b"PK\x03\x04xxxx"), "zip")
        self.assertEqual(pack_spool.sniff_attachment_kind(b"MZ\x90\x00"), "exe")
        self.assertEqual(pack_spool.sniff_attachment_kind(b"%PDF-1.7\n"), "pdf")
        self.assertIsNone(pack_spool.sniff_attachment_kind(b"\x89PNG\r\n\x1a\n"))
        self.assertIsNone(pack_spool.optimize_pdf_with_ghostscript(b"not a pdf"))
        self.assertIsNone(pack_spool.optimize_pdf_with_ghostscript(b""))

    def test_convert_woff_to_woff2_rejects_bad_input(self):
        self.assertIsNone(pack_spool.convert_woff_to_woff2(b""))
        self.assertIsNone(pack_spool.convert_woff_to_woff2(b"wOF2fake"))
        self.assertIsNone(pack_spool.convert_woff_to_woff2(b"wOFFgarbage"))

    def test_fingerprint_failure_does_not_break_packing(self):
        def boom(_item):
            raise RuntimeError("nope")

        items = [make_item("a.png", "image/png"), make_item("b.png", "image/png", sha="b" * 64)]
        kept, extra = pack_spool.plan_pack_items(items, fingerprint_for=boom)
        self.assertEqual(len(kept), 2)
        self.assertEqual(extra, [])

    def test_hamming_distance(self):
        self.assertEqual(pack_spool.hamming_distance(0, 0), 0)
        self.assertEqual(pack_spool.hamming_distance(0b1010, 0b1011), 1)
        self.assertEqual(pack_spool.hamming_distance(0xFF, 0), 8)

    def test_resolve_redirect_targets_retargets_duplicates(self):
        redirects = [("old.png", "b.png"), ("a.html", "index.html")]
        resolved = pack_spool.resolve_redirect_targets(redirects, [("b.png", "a.png")])
        self.assertEqual(resolved, [("old.png", "a.png"), ("a.html", "index.html")])
        self.assertEqual(redirects, [("old.png", "b.png"), ("a.html", "index.html")])

    def test_compute_dhash_rejects_garbage(self):
        self.assertIsNone(pack_spool.compute_dhash(b"not an image"))

    def _pil_image_bytes(self, fmt, **kwargs):
        from PIL import Image, ImageDraw

        img = Image.new("RGB", (16, 16), "white")
        draw = ImageDraw.Draw(img)
        draw.rectangle([2, 2, 13, 13], fill="black")
        buf = io.BytesIO()
        img.save(buf, format=fmt, **kwargs)
        return buf.getvalue()

    def test_pillow_same_image_dedup_and_animation_skip(self):
        try:
            from PIL import Image  # noqa: F401
        except Exception:
            self.skipTest("Pillow not available")
        png = self._pil_image_bytes("PNG")
        bmp = self._pil_image_bytes("BMP")  # same pixels, different bytes/sha
        self.assertEqual(pack_spool.compute_dhash(png), pack_spool.compute_dhash(bmp))
        data = {"a.png": png, "b.png": bmp}
        items = [
            make_item("a.png", "image/png", sha="a" * 64, size=len(png)),
            make_item("b.png", "image/bmp", sha="b" * 64, size=len(bmp)),
        ]
        kept, extra = pack_spool.plan_pack_items(
            items, fingerprint_for=lambda item: pack_spool.compute_dhash(data[item[0]]))
        # Packing order sorts by mimetype first, so image/bmp (b.png) is
        # canonical here and the PNG becomes the redirect.
        self.assertEqual([[i[0] for i in kept], extra], [["b.png"], [("a.png", "b.png")]])

        gif = io.BytesIO()
        frame1 = Image.new("RGB", (8, 8), "red")
        frame2 = Image.new("RGB", (8, 8), "blue")
        frame1.save(gif, format="GIF", save_all=True, append_images=[frame2])
        self.assertIsNone(pack_spool.compute_dhash(gif.getvalue()))  # animated: skipped


if __name__ == "__main__":
    unittest.main()
