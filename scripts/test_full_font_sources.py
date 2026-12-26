#!/usr/bin/env python3
"""Tests for the hand-maintained full-font source manifest downloader."""
from __future__ import annotations

import hashlib
import importlib.util
import io
import json
import pathlib
import sys
import tempfile
import unittest
import zipfile

sys.path.insert(0, str(pathlib.Path(__file__).parent))

import full_font_sources as ffs  # noqa: E402


def font_bytes(extra=b"") -> bytes:
    # Minimal valid sfnt magic prefix sufficient for the download guard.
    return b"\x00\x01\x00\x00" + extra


def make_zip(path: pathlib.Path, member: str, payload: bytes) -> str:
    with zipfile.ZipFile(path, "w") as zf:
        zf.writestr(member, payload)
    return hashlib.sha256(path.read_bytes()).hexdigest()


class FullFontSourcesTest(unittest.TestCase):
    def test_manifest_is_valid_and_contains_known_links(self):
        sources = ffs.load_full_font_sources()
        names = {s["name"] for s in sources}
        for expected in ("ChillKai", "Dream Han Sans CN W4", "OPPO Sans 4.0"):
            self.assertIn(expected, names)
        by_name = {s["name"]: s for s in sources}
        self.assertIn("ChillKai", by_name["ChillKai"]["url"])
        self.assertIn("DreamHanSansCN", by_name["Dream Han Sans CN W4"]["url"])
        self.assertIn("openfs.oppomobile.com", by_name["OPPO Sans 4.0"]["url"])

    def test_validation_rejects_bad_manifest(self):
        with tempfile.TemporaryDirectory() as td:
            p = pathlib.Path(td) / "sources.json"
            p.write_text(json.dumps({"version": 1, "fonts": [
                {"name": "A", "url": "ftp://example/a.ttf"}]}), encoding="utf-8")
            with self.assertRaises(ffs.FullFontSourceError):
                ffs.load_full_font_sources(p)

    def test_match_only_when_font_slice_prefix_present(self):
        source = {
            "name": "ChillKai",
            "slice_url_prefixes": [
                "cdn.jsdelivr.net/gh/WinterholdPrime/webfont_ChillKai@main/"
            ],
        }
        item = (
            "-/cdn.jsdelivr.net/gh/WinterholdPrime/webfont_ChillKai@main/a.woff2",
            None, "font/woff2", False, 0, 5, "a" * 64,
            "https://cdn.jsdelivr.net/gh/WinterholdPrime/webfont_ChillKai@main/a.woff2",
        )
        other = (
            "-/example.com/other.woff2", None, "font/woff2", False,
            0, 5, "a" * 64, "https://example.com/other.woff2",
        )
        self.assertTrue(ffs.source_matches_entries(source, [item]))
        self.assertFalse(ffs.source_matches_entries(source, [other]))
        self.assertEqual(ffs.needed_sources([item], [source]), [source])

    def test_manifest_font_number_validation(self):
        with tempfile.TemporaryDirectory() as td:
            p = pathlib.Path(td) / "sources.json"
            good = {"version": 1, "fonts": [{
                "name": "TTC", "url": "https://example.test/a.zip",
                "archive": "zip", "member": "A.ttc", "font_number": 1}]}
            p.write_text(json.dumps(good), encoding="utf-8")
            self.assertEqual(ffs.load_full_font_sources(p)[0]["font_number"], 1)
            for bad in (-1, True, "1"):
                bad_data = json.loads(json.dumps(good))
                bad_data["fonts"][0]["font_number"] = bad
                p.write_text(json.dumps(bad_data), encoding="utf-8")
                with self.assertRaises(ffs.FullFontSourceError):
                    ffs.load_full_font_sources(p)

    def test_match_jsdelivr_mirror_hosts(self):
        source = {
            "name": "Mirror Font",
            "slice_url_prefixes": [
                "cdn.jsdelivr.net/gh/User/Repo@main/fonts/"
            ],
        }
        fastly = (
            "-/fastly.jsdelivr.net/gh/User/Repo@main/fonts/a.woff2",
            None, "font/woff2", False, 0, 5, "a" * 64,
            "https://fastly.jsdelivr.net/gh/User/Repo@main/fonts/a.woff2",
        )
        gcore = (
            "-/gcore.jsdelivr.net/gh/User/Repo@main/fonts/b.woff2",
            None, "font/woff2", False, 0, 5, "a" * 64,
            "https://gcore.jsdelivr.net/gh/User/Repo@main/fonts/b.woff2",
        )
        self.assertTrue(ffs.source_matches_entries(source, [fastly]))
        self.assertTrue(ffs.source_matches_entries(source, [gcore]))

    @unittest.skipUnless(
        importlib.util.find_spec("fontTools") is not None,
        "fontTools not installed",
    )
    def test_visible_missing_ignores_blank_glyphs(self):
        from fontTools.fontBuilder import FontBuilder
        from fontTools.pens.ttGlyphPen import TTGlyphPen

        def make_font(cmap):
            fb = FontBuilder(1000, isTTF=True)
            glyph_order = [".notdef", "space", "A"]
            fb.setupGlyphOrder(glyph_order)
            fb.setupCharacterMap(cmap)
            empty = TTGlyphPen(None).glyph()
            pen = TTGlyphPen(None)
            pen.moveTo((100, 0))
            pen.lineTo((100, 700))
            pen.lineTo((600, 700))
            pen.lineTo((600, 0))
            pen.closePath()
            fb.setupGlyf({".notdef": empty, "space": empty, "A": pen.glyph()})
            fb.setupHorizontalMetrics({g: (600, 0) for g in glyph_order})
            fb.setupHorizontalHeader(ascent=800, descent=-200)
            fb.setupNameTable({"familyName": "Test", "styleName": "Regular"})
            fb.setupOS2()
            fb.setupPost()
            fb.setupMaxp()
            buf = io.BytesIO()
            fb.save(buf)
            return buf.getvalue()

        with tempfile.TemporaryDirectory() as td:
            root = pathlib.Path(td)
            pack = root / "blobs.pack"
            slice_font = make_font({0x41: "A", 0x00A0: "space", 0x00A7: "space"})
            pack.write_bytes(slice_font)
            entries = [(
                "-/example.test/slice.woff2", None, "font/woff2", False,
                0, len(slice_font), "a" * 64,
                "https://example.test/slice.woff2",
            )]
            source = {"name": "Test"}
            # Full source lacks blank U+00A0/U+00A7 but has visible U+0041.
            prepared = root / "full.ttf"
            prepared.write_bytes(make_font({0x41: "A"}))
            self.assertEqual(ffs.visible_missing_codepoints(
                source, prepared, entries, pack), set())
            # Full source lacks visible U+0041: must still be reported.
            prepared.write_bytes(make_font({0x20: "space"}))
            self.assertEqual(ffs.visible_missing_codepoints(
                source, prepared, entries, pack), {0x41})

    def test_prepare_zip_source_uses_fetcher_and_cache(self):
        with tempfile.TemporaryDirectory() as td:
            root = pathlib.Path(td)
            archive = root / "font.zip"
            sha = make_zip(archive, "Fonts/Regular.otf", font_bytes(b"payload"))
            source = {
                "name": "Example Font",
                "url": "https://example.test/font.zip",
                "sha256": sha,
                "archive": "zip",
                "member": "Fonts/Regular.otf",
                "slice_url_prefixes": ["example.test/"],
            }
            calls = []

            def fetcher(url, dest):
                calls.append(url)
                pathlib.Path(dest).write_bytes(archive.read_bytes())

            cache = root / "cache"
            out = ffs.prepare_source(source, cache, fetcher=fetcher)
            self.assertTrue(out.is_file())
            self.assertEqual(out.read_bytes(), font_bytes(b"payload"))
            self.assertEqual(calls, ["https://example.test/font.zip"])
            # Cached result avoids a second network fetch.
            out2 = ffs.prepare_source(source, cache, fetcher=fetcher)
            self.assertEqual(out2, out)
            self.assertEqual(calls, ["https://example.test/font.zip"])

    def test_prepare_zip_source_finds_member_by_basename(self):
        with tempfile.TemporaryDirectory() as td:
            root = pathlib.Path(td)
            archive = root / "font.zip"
            sha = make_zip(archive, "乱码目录/ChillDuanHeiSongPro_Regular.otf",
                           font_bytes(b"payload"))
            source = {
                "name": "Duan", "url": "https://example.test/x.zip",
                "sha256": sha, "archive": "zip",
                "member": "ChillDuanHeiSongPro_Regular.otf",
                "slice_url_prefixes": [],
            }
            def fetcher(url, dest):
                pathlib.Path(dest).write_bytes(archive.read_bytes())
            out = ffs.prepare_source(source, root / "cache", fetcher=fetcher)
            self.assertEqual(out.read_bytes(), font_bytes(b"payload"))

    def test_prepare_rejects_checksum_and_non_font(self):
        with tempfile.TemporaryDirectory() as td:
            root = pathlib.Path(td)
            archive = root / "font.zip"
            make_zip(archive, "font.ttf", b"not a font")
            source = {
                "name": "Bad", "url": "https://example.test/bad.zip",
                "sha256": "0" * 64, "archive": "zip", "member": "font.ttf",
                "slice_url_prefixes": [],
            }
            def fetcher(url, dest):
                pathlib.Path(dest).write_bytes(archive.read_bytes())
            with self.assertRaises(ffs.FullFontSourceError):
                ffs.prepare_source(source, root / "cache", fetcher=fetcher)
            source["sha256"] = hashlib.sha256(archive.read_bytes()).hexdigest()
            with self.assertRaises(ffs.FullFontSourceError):
                ffs.prepare_source(source, root / "cache2", fetcher=fetcher)

    def test_ensure_needed_sources_keeps_slice_fallback_on_error(self):
        with tempfile.TemporaryDirectory() as td:
            root = pathlib.Path(td)
            manifest = root / "sources.json"
            manifest.write_text(json.dumps({"version": 1, "fonts": [{
                "name": "Missing", "url": "https://example.test/missing.zip",
                "archive": "zip", "member": "x.ttf",
                "slice_url_prefixes": ["example.test/font/"],
            }, {
                "name": "Unused", "url": "https://example.test/unused.zip",
                "archive": "zip", "member": "u.ttf",
                "slice_url_prefixes": ["unused.test/"],
            }]}), encoding="utf-8")
            entries = [(
                "-/example.test/font/a.woff2", None, "font/woff2", False,
                0, 1, "a" * 64, "https://example.test/font/a.woff2")]
            def fetcher(url, dest):
                raise OSError("offline")
            messages = []
            results = ffs.ensure_needed_sources(
                entries, sources_path=manifest, cache_dir=root / "cache",
                fetcher=fetcher, log=messages.append)
            self.assertEqual(len(results), 1)
            self.assertEqual(results[0]["name"], "Missing")
            self.assertIsNotNone(results[0]["error"])
            self.assertTrue(any("keeping slices" in msg for msg in messages))


if __name__ == "__main__":
    unittest.main()
