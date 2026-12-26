#!/usr/bin/env python3
"""Pack a Go-produced rewrite spool into a ZIM using libzim/zimscraperlib.

The Go rewriter writes (format 2):
  spool/manifest.json     {"format": 2, "blob_file": "blobs.pack", ...}
  spool/entries.jsonl     item/redirect lines; items carry blob_offset+size
  spool/blobs.pack        raw contents concatenated in write order;
                          blob_offset is a byte offset into this file and
                          size is the byte length (deduplicated contents
                          may share the same offset)

This script only handles packaging/indexing; all URL rewriting is done in Go.
Spool validation runs before libzim is imported/started, so a malformed
spool fails fast without creating a partial ZIM.
"""
from __future__ import annotations

import argparse
import base64
import datetime as dt
import importlib.resources
import io
import json
import math
import mimetypes
import os
import pathlib
import re
import sys

DEFAULT_ILLUSTRATION = base64.b64decode(
    "iVBORw0KGgoAAAANSUhEUgAAADAAAAAwAQMAAABtzGvEAAAAGXRFWHRTb2Z0d2FyZQBB"
    "ZG9iZSBJbWFnZVJlYWR5ccllPAAAAANQTFRFR3BMgvrS0gAAAAF0Uk5TAEDm2GYAAAAN"
    "SURBVBjTY2AYBdQEAAFQAAGn4toWAAAAAElFTkSuQmCC"
)

EXPECTED_FORMAT = 2

# libzim cluster sizing (--cluster-size). 8 MiB balances compression ratio
# against per-item decompression cost; the range is enforced before libzim
# is imported so a typo fails fast instead of mid-pack.
DEFAULT_CLUSTER_SIZE = 8 * 1024 * 1024
MIN_CLUSTER_SIZE = 64 * 1024
MAX_CLUSTER_SIZE = 256 * 1024 * 1024
_CLUSTER_SIZE_RE = re.compile(
    r"^\s*(\d+)\s*([KMG](?:I?B)?)?\s*$", re.IGNORECASE)
_CLUSTER_MULTIPLIERS = {"": 1, "K": 1024, "M": 1024 ** 2, "G": 1024 ** 3}


def parse_cluster_size(value) -> int:
    """Parse a cluster size given as bytes or with a K/M/G suffix.

    Accepts e.g. ``1048576``, ``64K``, ``8M``, ``1G`` (case-insensitive,
    optional ``B``/``iB`` after the suffix). Raises ValueError for anything
    malformed or outside [MIN_CLUSTER_SIZE, MAX_CLUSTER_SIZE].
    """
    if isinstance(value, bool):
        raise ValueError(f"invalid cluster size: {value!r}")
    if isinstance(value, int):
        size = value
    elif isinstance(value, str):
        match = _CLUSTER_SIZE_RE.match(value)
        if match is None:
            raise ValueError(
                f"invalid cluster size: {value!r} "
                "(expected bytes or a K/M/G suffix, e.g. 8M)")
        suffix = (match.group(2) or "").upper().rstrip("B") or ""
        # The regex admits e.g. "KB"/"KiB"; normalise to the single letter.
        if suffix.endswith("I"):
            suffix = suffix[:-1]
        size = int(match.group(1)) * _CLUSTER_MULTIPLIERS[suffix]
    else:
        raise ValueError(f"invalid cluster size: {value!r}")
    if not MIN_CLUSTER_SIZE <= size <= MAX_CLUSTER_SIZE:
        raise ValueError(
            f"cluster size {size} out of range "
            f"[{MIN_CLUSTER_SIZE}, {MAX_CLUSTER_SIZE}] bytes: {value!r}")
    return size


class SpoolError(ValueError):
    """Malformed/incomplete spool; reported before libzim is started."""


# A validated item is kept as a plain tuple to keep the 200k-entry pack loop
# allocation-light: (path, title|None, mimetype, front, blob_offset, size,
# sha256, source_url) — old test tuples may omit the final source_url.
# A validated redirect is (path, target).


def _require_str(entry: dict, key: str, where: str) -> str:
    value = entry.get(key)
    if not isinstance(value, str) or not value:
        raise SpoolError(f"{where}: missing/invalid {key!r}")
    return value


def _require_nonneg_int(entry: dict, key: str, where: str) -> int:
    value = entry.get(key)
    # bool is a subclass of int; a JSON true/false here is a malformed spool.
    if isinstance(value, bool) or not isinstance(value, int) or value < 0:
        raise SpoolError(f"{where}: missing/invalid {key!r}: {value!r}")
    return value


def _validate_zim_path(path: str, where: str) -> str:
    # ZIM paths are libzim entry keys, not filesystem paths; they may contain
    # empty segments, query strings, etc. Only reject NUL/empty values.
    if not path or "\x00" in path:
        raise SpoolError(f"{where}: invalid ZIM path: {path!r}")
    return path


def load_and_validate(spool: pathlib.Path):
    """Load manifest+entries and validate the whole spool against the pack file.

    Returns (manifest, items, redirects, pack_path). Raises SpoolError on any
    problem; performs no libzim work and reads no blob bytes.
    """
    try:
        manifest = json.loads((spool / "manifest.json").read_text(encoding="utf-8"))
    except FileNotFoundError:
        raise SpoolError(f"missing manifest.json in spool: {spool}") from None
    except (OSError, UnicodeDecodeError, json.JSONDecodeError) as ex:
        raise SpoolError(f"invalid manifest.json in {spool}: {ex}") from None
    if not isinstance(manifest, dict):
        raise SpoolError("manifest.json: expected a JSON object")

    fmt = manifest.get("format")
    if fmt != EXPECTED_FORMAT:
        raise SpoolError(
            f"unsupported spool format: {fmt!r} (expected {EXPECTED_FORMAT}); "
            "re-run the Go rewriter to produce a format 2 spool"
        )
    blob_file = manifest.get("blob_file")
    if not isinstance(blob_file, str) or not blob_file:
        raise SpoolError(
            "manifest.json: missing 'blob_file' (expected e.g. \"blobs.pack\" "
            f"for format {EXPECTED_FORMAT} spools)"
        )
    blob_rel = pathlib.PurePath(blob_file)
    if blob_rel.is_absolute() or ".." in blob_rel.parts:
        raise SpoolError(f"manifest.json: invalid blob_file: {blob_file!r}")
    pack_path = spool / blob_file
    try:
        pack_size = pack_path.stat().st_size
    except OSError:
        raise SpoolError(f"missing blob file: {pack_path}") from None

    for key in ("name", "main_path"):
        if not isinstance(manifest.get(key), str) or not manifest.get(key):
            raise SpoolError(f"manifest.json: missing/invalid {key!r}")
    # title may be empty (metadata falls back to "Untitled"), but must exist.
    if not isinstance(manifest.get("title"), str):
        raise SpoolError("manifest.json: missing/invalid 'title'")

    entries_path = spool / "entries.jsonl"
    if not entries_path.is_file():
        raise SpoolError("missing entries.jsonl")

    items = []
    redirects = []
    seen_paths = set()
    try:
        fh = entries_path.open(encoding="utf-8")
    except OSError as ex:
        raise SpoolError(f"cannot read entries.jsonl: {ex}") from None
    with fh:
        for lineno, line in enumerate(fh, 1):
            if not line.strip():
                continue
            where = f"entries.jsonl:{lineno}"
            try:
                entry = json.loads(line)
            except json.JSONDecodeError as ex:
                raise SpoolError(f"{where}: invalid JSON: {ex}") from None
            if not isinstance(entry, dict):
                raise SpoolError(f"{where}: expected a JSON object")
            kind = entry.get("kind")
            if kind == "item":
                path = _validate_zim_path(_require_str(entry, "path", where), where)
                sha256 = _require_str(entry, "sha256", where)
                offset = _require_nonneg_int(entry, "blob_offset", where)
                size = _require_nonneg_int(entry, "size", where)
                if offset + size > pack_size:
                    raise SpoolError(
                        f"{where}: blob range out of bounds for {path}: "
                        f"offset={offset} size={size} but {blob_file} is {pack_size} bytes"
                    )
                title = entry.get("title")
                if title is not None and not isinstance(title, str):
                    raise SpoolError(f"{where}: invalid 'title'")
                mimetype = entry.get("mimetype")
                if mimetype is not None and not isinstance(mimetype, str):
                    raise SpoolError(f"{where}: invalid 'mimetype'")
                front = entry.get("front", False)
                if not isinstance(front, bool):
                    raise SpoolError(f"{where}: invalid 'front'")
                if path in seen_paths:
                    raise SpoolError(f"duplicate path in spool: {path}")
                seen_paths.add(path)
                source_url = entry.get("source_url")
                if source_url is not None and not isinstance(source_url, str):
                    raise SpoolError(f"{where}: invalid 'source_url'")
                items.append(
                    (path, title or None, mimetype or "application/octet-stream",
                     front, offset, size, sha256, source_url or "")
                )
            elif kind == "redirect":
                rpath = _validate_zim_path(_require_str(entry, "path", where), where)
                target = _validate_zim_path(_require_str(entry, "target", where), where)
                if rpath in seen_paths:
                    raise SpoolError(f"duplicate path in spool: {rpath}")
                seen_paths.add(rpath)
                redirects.append((rpath, target))
            else:
                raise SpoolError(f"{where}: unknown entry kind: {kind!r}")
    return manifest, items, redirects, pack_path


def read_at(fd: int, offset: int, size: int) -> bytes:
    """Read exactly ``size`` bytes at ``offset`` via pread (no seek state)."""
    if size == 0:
        return b""
    chunks = []
    pos = offset
    remaining = size
    while remaining > 0:
        if hasattr(os, "pread"):
            chunk = os.pread(fd, remaining, pos)
        else:
            os.lseek(fd, pos, os.SEEK_SET)
            chunk = os.read(fd, remaining)
        if not chunk:
            raise SpoolError(
                f"short read from blob file at offset {offset}: "
                f"wanted {size} bytes, got {size - remaining}"
            )
        chunks.append(chunk)
        pos += len(chunk)
        remaining -= len(chunk)
    return chunks[0] if len(chunks) == 1 else b"".join(chunks)


def read_pack_range(pack_path: pathlib.Path, offset: int, size: int) -> bytes:
    fd = os.open(pack_path, os.O_RDONLY)
    try:
        return read_at(fd, offset, size)
    finally:
        os.close(fd)


# --- compression policy, packing order and media deduplication -----------
# All pure (no libzim/Pillow import) so they are unit-testable without the
# packing environment.

_COMPRESSIBLE_MIMETYPES = {
    "application/ecmascript",
    "application/javascript",
    "application/json",
    "application/typescript",
    "application/x-ecmascript",
    "application/x-javascript",
    "application/x-typescript",
    "application/xml",
}
# Raw TTF/OTF/EOT fonts are not intrinsically compressed; zstd can still
# shrink them. WOFF/WOFF2 are already compressed and must stay untouched.
_COMPRESSIBLE_FONT_MIMETYPES = {
    "application/font-sfnt",
    "application/vnd.ms-fontobject",
    "application/x-font-otf",
    "application/x-font-ttf",
    "font/opentype",
    "font/otf",
    "font/sfnt",
    "font/ttf",
}
# Already-compressed / binary media: never let a filename extension talk us
# into compressing these again.
_NEVER_COMPRESS_MIMETYPES = {
    "application/font-woff",
    "application/font-woff2",
    "application/gzip",
    "application/octet-stream",
    "application/pdf",
    "application/wasm",
    "application/x-7z-compressed",
    "application/x-bzip2",
    "application/x-gzip",
    "application/x-rar-compressed",
    "application/x-zstd",
    "application/zip",
    "application/zstd",
}
_GENERIC_MIMETYPES = {"", "application/octet-stream", "binary/octet-stream"}


def _base_mimetype(mimetype) -> str:
    if not isinstance(mimetype, str):
        return ""
    return mimetype.split(";", 1)[0].strip().lower()


def _guessed_mimetype(path: str) -> str:
    if not path:
        return ""
    clean = path.split("?", 1)[0].split("#", 1)[0]
    return (mimetypes.guess_type(clean)[0] or "").lower()


def should_compress(mimetype, path: str = "") -> bool:
    """Whether libzim should compress an item of this type.

    Text/HTML/CSS/JS/JSON/XML/SVG (any ``text/*``, ``+json``/``+xml``
    suffix or a known script/data type) compress well. Raster images,
    audio/video, fonts, PDF, archives and wasm are already compressed, so
    recompression only burns CPU. Unknown types are conservative (no
    compression) unless the path extension clearly names a text type.
    """
    base = _base_mimetype(mimetype)
    if base.startswith("text/") or base in _COMPRESSIBLE_MIMETYPES:
        return True
    if base in _COMPRESSIBLE_FONT_MIMETYPES:
        return True
    if base == "image/svg+xml" or base.endswith("+json") or base.endswith("+xml"):
        return True
    if base in _NEVER_COMPRESS_MIMETYPES:
        # A clear extension may still rescue a generic octet-stream label.
        if base in _GENERIC_MIMETYPES:
            guessed = _guessed_mimetype(path)
            if guessed and guessed != base:
                return should_compress(guessed)
        return False
    if base.startswith(("audio/", "video/", "font/")):
        return False
    if base.startswith("image/"):  # svg handled above
        return False
    if base.startswith(("application/font", "application/x-font")):
        return False
    # Indeterminate (generic or unrecognised application/* etc.): fall back
    # to the path extension, otherwise stay conservative.
    guessed = _guessed_mimetype(path)
    if guessed and guessed != base:
        return should_compress(guessed)
    return False


def _effective_mimetype(item) -> str:
    """The item's declared mimetype, with an extension guess for generic ones."""
    base = _base_mimetype(item[2])
    if base in _GENERIC_MIMETYPES:
        return _guessed_mimetype(item[0]) or base
    return base


def _is_media_item(item) -> bool:
    base = _effective_mimetype(item)
    return (
        base.startswith(("image/", "audio/", "video/", "font/",
                         "application/font", "application/x-font"))
    )


def _is_raster_image(item) -> bool:
    base = _effective_mimetype(item)
    return base.startswith("image/") and base != "image/svg+xml"


_WOFF_MIMETYPES = {"font/woff", "application/font-woff", "application/x-font-woff"}


def convert_woff_to_woff2(data: bytes):
    """Losslessly re-encode WOFF 1 bytes as WOFF2 if it gets smaller.

    Returns the WOFF2 payload, or None for non-WOFF data, missing
    fontTools/brotli, decode errors, or when the result is not smaller.
    """
    if not data or data[:4] != b"wOFF":
        return None
    try:
        from fontTools.ttLib import TTFont
    except Exception:
        return None
    try:
        font = TTFont(
            io.BytesIO(data),
            recalcBBoxes=False,
            recalcTimestamp=False,
        )
        font.flavor = "woff2"
        output = io.BytesIO()
        font.save(output)
        converted = output.getvalue()
    except Exception:
        return None
    if not converted.startswith(b"wOF2") or len(converted) >= len(data):
        return None
    return converted


def _convert_woff_worker(task):
    """Process-pool worker: read one spool range and convert WOFF -> WOFF2."""
    pack_path, offset, size = task
    try:
        with open(pack_path, "rb") as pack_file:
            pack_file.seek(offset)
            data = pack_file.read(size)
    except OSError:
        return None
    return convert_woff_to_woff2(data)


_EXCLUDED_ATTACHMENT_MIMETYPES = {
    "application/vnd.microsoft.portable-executable",
    "application/vnd.rar",
    "application/x-dosexec",
    "application/x-msdos-program",
    "application/x-msdownload",
    "application/x-rar",
    "application/x-rar-compressed",
    "application/x-zip",
    "application/x-zip-compressed",
    "application/zip",
}
_GENERIC_ATTACHMENT_MIMETYPES = {
    "",
    "application/octet-stream",
    "binary/octet-stream",
}


def sniff_attachment_kind(header: bytes):
    """Identify RAR/ZIP/EXE/PDF by magic bytes (never by path extension)."""
    if header.startswith(b"Rar!\x1a\x07"):
        return "rar"
    if header[:4] in (b"PK\x03\x04", b"PK\x05\x06", b"PK\x07\x08"):
        return "zip"
    if header[:2] == b"MZ":
        return "exe"
    if header.startswith(b"%PDF-"):
        return "pdf"
    return None


def filter_excluded_attachments(items, redirects, pack_path):
    """Filter RAR/ZIP/EXE items by declared MIME or generic-content magic.

    The path extension is never used. A declared archive/executable MIME is
    excluded directly; generic octet-stream/empty items are sniffed from the
    blob header so a mislabeled archive is still caught. PDFs (declared MIME
    or generic %PDF- magic) are retained and returned in ``pdf_keys`` for
    optional optimization.

    Returns ``(kept_items, filtered_redirects, excluded_count,
    excluded_bytes, pdf_keys)``.
    """
    kept = []
    excluded_paths = set()
    excluded_count = 0
    excluded_bytes = 0
    pdf_keys = set()
    with open(pack_path, "rb") as pack_file:
        fd = pack_file.fileno()
        for item in items:
            base = _base_mimetype(item[2])
            kind = None
            if base in _GENERIC_ATTACHMENT_MIMETYPES:
                try:
                    header = os.pread(fd, 16, item[4]) if item[5] else b""
                except OSError:
                    header = b""
                kind = sniff_attachment_kind(header)
            excluded = base in _EXCLUDED_ATTACHMENT_MIMETYPES or (
                base in _GENERIC_ATTACHMENT_MIMETYPES
                and kind in ("rar", "zip", "exe")
            )
            if excluded:
                excluded_paths.add(item[0])
                excluded_count += 1
                excluded_bytes += item[5]
                continue
            if base == "application/pdf" or kind == "pdf":
                pdf_keys.add((item[4], item[5]))
            kept.append(item)
    filtered_redirects = [
        (path, target)
        for path, target in redirects
        if path not in excluded_paths and target not in excluded_paths
    ]
    return kept, filtered_redirects, excluded_count, excluded_bytes, pdf_keys


def optimize_pdf_with_ghostscript(data: bytes, gs_binary: str = "gs"):
    """Recompress a PDF with Ghostscript /prepress if it gets smaller.

    /prepress can resample/re-encode embedded images, so this is treated as
    a quality-tradeoff optimization, not lossless. Returns None on failure,
    non-PDF input, or no size reduction.
    """
    if not data or not data.startswith(b"%PDF-"):
        return None
    import shutil
    import subprocess
    import tempfile

    if shutil.which(gs_binary) is None:
        return None
    try:
        with tempfile.TemporaryDirectory(prefix="pdfopt-") as tmpdir:
            input_path = os.path.join(tmpdir, "input.pdf")
            output_path = os.path.join(tmpdir, "output.pdf")
            with open(input_path, "wb") as input_file:
                input_file.write(data)
            command = [
                gs_binary,
                "-q",
                "-dNOPAUSE",
                "-dBATCH",
                "-dSAFER",
                "-sDEVICE=pdfwrite",
                "-dCompatibilityLevel=1.7",
                "-dPDFSETTINGS=/prepress",
                "-dDetectDuplicateImages=true",
                "-dCompressFonts=true",
                "-dAutoRotatePages=/None",
                f"-sOutputFile={output_path}",
                input_path,
            ]
            result = subprocess.run(
                command,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.PIPE,
                timeout=300,
                check=False,
            )
            if result.returncode != 0 or not os.path.exists(output_path):
                return None
            with open(output_path, "rb") as output_file:
                converted = output_file.read()
    except Exception:
        return None
    if not converted.startswith(b"%PDF-") or len(converted) >= len(data):
        return None
    return converted


def _optimize_pdf_worker(task):
    pack_path, offset, size, gs_binary = task
    try:
        with open(pack_path, "rb") as pack_file:
            pack_file.seek(offset)
            data = pack_file.read(size)
    except OSError:
        return None
    return optimize_pdf_with_ghostscript(data, gs_binary)


def sort_items_for_packing(items):
    """Deterministic write order: compressible (text) items first, then by
    mimetype, then path -- so libzim clusters group like-with-like and share
    a compression policy. Returns a new list; ``items`` keeps spool order."""
    def key(item):
        return (0 if should_compress(item[2], item[0]) else 1,
                _base_mimetype(item[2]), item[0])

    return sorted(items, key=key)


def hamming_distance(a: int, b: int) -> int:
    return bin(a ^ b).count("1")


def compute_dhash(data: bytes):
    """64-bit dHash of a still image as ``((width, height), hash)``, or None.

    Returns None when Pillow is unavailable, the bytes do not decode, or the
    image is animated -- perceptual dedup is skipped for that item. Pillow
    is imported lazily so packing works without it.
    """
    if getattr(compute_dhash, "_pil_unavailable", False):
        return None
    try:
        from PIL import Image
    except Exception:
        compute_dhash._pil_unavailable = True  # don't retry per image
        return None
    import io

    try:
        with Image.open(io.BytesIO(data)) as image:
            if getattr(image, "is_animated", False):
                return None
            if getattr(image, "n_frames", 1) > 1:
                return None
            size = image.size
            gradient = image.convert("L").resize((9, 8))
            pixels = gradient.tobytes()
    except Exception:
        return None
    value = 0
    for row in range(8):
        base = row * 9
        for col in range(8):
            value = (value << 1) | (1 if pixels[base + col] > pixels[base + col + 1] else 0)
    return size, value


def plan_pack_items(items, *, dedup_enabled: bool = True, fingerprint_for=None):
    """Sort items for packing and plan media deduplication.

    Returns ``(kept_items, extra_redirects)``: items to write as real
    entries, and ``(duplicate_path, canonical_path)`` redirects for media
    items that were skipped. Exact duplicates share (sha256, size) with a
    kept item. Near-duplicates are static raster images with the same
    reduced aspect ratio whose dHash (from ``fingerprint_for(item)`` ->
    ``((w, h), hash)`` or None) is within Hamming distance 1 of a kept
    image. Cross-resolution matches are allowed; the canonical is the
    image with the largest pixel area (then larger byte size, then path
    order) so a high-resolution original is never downgraded to a
    thumbnail. The first item in packing order is canonical for exact
    duplicates. Non-media items are never deduplicated, and a fingerprint
    provider that raises or returns None simply disables the perceptual
    check for that item.
    """
    ordered = sort_items_for_packing(items)
    if not dedup_enabled:
        return list(ordered), []

    kept = []
    exact_target = {}   # duplicate path -> exact-dedup representative path
    exact_by_key = {}   # (sha256, size) -> first representative path
    for item in ordered:
        path = item[0]
        if _is_media_item(item):
            sha256, size = item[6], item[5]
            exact_key = (sha256, size) if sha256 else None
            if exact_key is not None and exact_key in exact_by_key:
                exact_target[path] = exact_by_key[exact_key]
                continue
            if exact_key is not None:
                exact_by_key[exact_key] = path
        kept.append(item)

    perceptual_target = {}
    if fingerprint_for is not None:
        candidates = []
        for item in kept:
            if not _is_raster_image(item):
                continue
            try:
                fingerprint = fingerprint_for(item)
            except Exception:
                fingerprint = None
            if fingerprint is None:
                continue
            dimensions, dhash = fingerprint
            if not dimensions or len(dimensions) != 2:
                continue
            width, height = dimensions
            if width <= 0 or height <= 0:
                continue
            divisor = math.gcd(width, height)
            aspect = (width // divisor, height // divisor)
            candidates.append((-width * height, -item[5], item[0], aspect, dhash))
        candidates.sort(key=lambda row: row[:3])
        perceptual = {}  # (reduced aspect ratio, dhash) -> canonical path
        for _area, _size, path, aspect, dhash in candidates:
            canonical = None
            candidates_hash = [dhash]
            candidates_hash.extend(dhash ^ (1 << bit) for bit in range(64))
            for candidate_hash in candidates_hash:
                canonical_path = perceptual.get((aspect, candidate_hash))
                if canonical_path is not None:
                    canonical = canonical_path
                    break
            if canonical is not None:
                perceptual_target[path] = canonical
            else:
                perceptual[(aspect, dhash)] = path

    if not exact_target and not perceptual_target:
        return kept, []

    final_kept = []
    extra_redirects = []
    for item in ordered:
        path = item[0]
        if path in exact_target:
            target = exact_target[path]
            target = perceptual_target.get(target, target)
            extra_redirects.append((path, target))
        elif path in perceptual_target:
            extra_redirects.append((path, perceptual_target[path]))
        else:
            final_kept.append(item)
    return final_kept, extra_redirects


def resolve_redirect_targets(redirects, extra_redirects):
    """Original redirects, retargeted past deduplicated media paths.

    A redirect to a skipped duplicate would otherwise become a redirect
    chain (which libzim drops at finish time); pointing it at the canonical
    item preserves its destination. The input list is not mutated.
    """
    canonical = dict(extra_redirects)
    return [(path, canonical.get(target, target)) for path, target in redirects]


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("spool", type=pathlib.Path)
    ap.add_argument("output", type=pathlib.Path)
    ap.add_argument("--zim-file", default="scp-wiki-cn.zim")
    ap.add_argument("--custom-css", type=pathlib.Path)
    ap.add_argument("--illustration", type=pathlib.Path)
    ap.add_argument("--workers", type=int, default=os.cpu_count() or 4)
    ap.add_argument("--cluster-size", default="8M",
                    help="libzim cluster size: bytes or K/M/G suffix, e.g. 8M "
                         f"(default: 8M; range {MIN_CLUSTER_SIZE}-{MAX_CLUSTER_SIZE} bytes)")
    ap.add_argument("--no-image-dedup", action="store_true",
                    help="disable exact/near-duplicate media deduplication "
                         "(duplicate media is written as its own item instead of a redirect)")
    ap.add_argument("--no-woff2", dest="convert_woff", action="store_false",
                    help="keep WOFF 1 fonts as-is instead of losslessly "
                         "upgrading smaller WOFF2 outputs")
    ap.add_argument("--keep-attachments", dest="exclude_attachments",
                    action="store_false",
                    help="keep RAR/ZIP/EXE attachments instead of filtering "
                         "them by MIME/magic content")
    ap.add_argument("--no-pdf-optimize", dest="optimize_pdf",
                    action="store_false",
                    help="skip Ghostscript /prepress PDF compression")
    ap.add_argument("--full-font-sources", type=pathlib.Path,
                    default=pathlib.Path(__file__).resolve().with_name("full_font_sources.json"),
                    help="hand-maintained full-font direct-link manifest "
                         "(default: scripts/full_font_sources.json)")
    ap.add_argument("--no-full-fonts", dest="full_fonts", action="store_false",
                    help="disable automatic download/checking of full fonts")
    ap.add_argument("--font-cache", type=pathlib.Path,
                    help="cache directory for downloaded full fonts "
                         "(default: <spool parent>/font-cache)")
    ap.add_argument("--woff2-compress", type=pathlib.Path,
                    help="woff2_compress executable (default: WOFF2_COMPRESS or PATH)")
    ap.add_argument("--gs-binary", default="gs",
                    help="Ghostscript executable for PDF compression (default: gs)")
    ap.add_argument("--overwrite", action="store_true")
    args = ap.parse_args()

    try:
        cluster_size = parse_cluster_size(args.cluster_size)
    except ValueError as ex:
        print(f"invalid --cluster-size: {ex}", file=sys.stderr)
        return 2

    spool = args.spool
    if (
        not args.zim_file
        or "/" in args.zim_file
        or "\\" in args.zim_file
        or args.zim_file in (".", "..")
    ):
        print(f"invalid --zim-file (must be a plain filename): {args.zim_file!r}", file=sys.stderr)
        return 2
    try:
        manifest, entries, redirects, pack_path = load_and_validate(spool)
    except SpoolError as ex:
        print(ex, file=sys.stderr)
        return 2

    out_dir = args.output
    out_dir.mkdir(parents=True, exist_ok=True)
    final_path = out_dir / args.zim_file
    tmp_path = out_dir / (args.zim_file + ".tmp")
    if final_path.exists() and not args.overwrite:
        print(f"ZIM exists: {final_path}; pass --overwrite", file=sys.stderr)
        return 2
    if tmp_path.exists():
        tmp_path.unlink()

    kept_entries, filtered_redirects, excluded_count, excluded_bytes, pdf_keys = (
        filter_excluded_attachments(entries, redirects, pack_path)
    )
    if args.exclude_attachments:
        entries = kept_entries
        redirects = filtered_redirects
        if excluded_count:
            print(
                f"excluded attachments: items={excluded_count} "
                f"bytes={excluded_bytes} (MIME/magic RAR/ZIP/EXE)",
                flush=True,
            )

    custom_css_bytes = None
    if args.custom_css:
        try:
            custom_css_bytes = args.custom_css.read_bytes()
        except OSError as ex:
            print(f"cannot read --custom-css {args.custom_css}: {ex}", file=sys.stderr)
            return 2

    # Optional full-font replacement: the manifest is hand-maintained and only
    # sources matching this spool's font slices are downloaded. Each compatible
    # source is converted to WOFF2, checked against the slice cmaps, and its
    # slice URLs become redirects to one WOFF2 item. Failure keeps the slices.
    full_font_items = []
    if args.full_fonts:
        import full_font_sources

        font_cache = args.font_cache or (out_dir.parent / "font-cache")
        try:
            font_results = full_font_sources.ensure_needed_sources(
                entries,
                sources_path=args.full_font_sources,
                cache_dir=font_cache,
                log=lambda message: print(message, flush=True),
            )
            if not font_results:
                print("full fonts: no matching manifest entries; using spool slices", flush=True)
            full_redirect_map = {}
            used_paths = set()
            slice_bytes_total = 0
            woff2_bytes_total = 0
            candidates = []
            for record in font_results:
                if record.get("error"):
                    continue
                source = record.get("source")
                if not source:
                    continue
                matched = full_font_sources.matching_font_entries(entries, source)
                if matched:
                    candidates.append((source, record["path"], matched))

            def convert_one(candidate):
                source, prepared_path, matched = candidate
                try:
                    woff2_path, slice_bytes, woff2_bytes = (
                        full_font_sources.prepare_woff2_replacement(
                            source, prepared_path, matched, pack_path, font_cache,
                            woff2_compress=args.woff2_compress))
                    return source, matched, woff2_path, slice_bytes, woff2_bytes, None
                except Exception as ex:
                    return source, matched, None, 0, 0, str(ex)

            if candidates:
                import concurrent.futures

                workers = min(8, len(candidates), os.cpu_count() or 1)
                with concurrent.futures.ThreadPoolExecutor(
                        max_workers=workers) as executor:
                    converted = list(executor.map(convert_one, candidates))
            else:
                converted = []
            for source, matched, woff2_path, slice_bytes, woff2_bytes, error in converted:
                if error:
                    print(f"full font fallback: {source['name']}: {error}; keeping slices",
                          file=sys.stderr, flush=True)
                    continue
                if woff2_bytes >= slice_bytes:
                    print(f"full font skipped (no size benefit): {source['name']} "
                          f"slices={slice_bytes} woff2={woff2_bytes}", flush=True)
                    continue
                slug = full_font_sources.source_slug(source)
                full_path = f"-/__full-fonts/{slug}.woff2"
                n = 2
                while full_path in used_paths:
                    full_path = f"-/__full-fonts/{slug}-{n}.woff2"
                    n += 1
                used_paths.add(full_path)
                full_font_items.append((full_path, woff2_path, source["name"]))
                for item in matched:
                    full_redirect_map[item[0]] = full_path
                slice_bytes_total += slice_bytes
                woff2_bytes_total += woff2_bytes
                print(f"full font ready for replacement: {source['name']} "
                      f"slices={slice_bytes} -> woff2={woff2_bytes}", flush=True)
            if full_redirect_map:
                entries = [item for item in entries
                           if item[0] not in full_redirect_map]
                redirects = [(path, full_redirect_map.get(target, target))
                             for path, target in redirects]
                redirects.extend(full_redirect_map.items())
                print(f"full fonts: groups={len(full_font_items)} "
                      f"slices={len(full_redirect_map)} "
                      f"slices_bytes={slice_bytes_total} "
                      f"woff2_bytes={woff2_bytes_total} "
                      f"saved={slice_bytes_total - woff2_bytes_total}",
                      flush=True)
            failed = [item for item in font_results if item.get("error")]
            if failed:
                print(f"full fonts: {len(failed)} unavailable; "
                      "their spool slices will be used", file=sys.stderr, flush=True)
        except Exception as ex:
            print(f"full fonts: skipped ({ex}); using spool slices",
                  file=sys.stderr, flush=True)

    # Import libzim only after the spool is fully validated; this also keeps
    # --help and spool validation usable without a libzim environment.
    import xml.parsers.expat  # noqa: F401  # preload before libzim/cairosvg

    try:
        from zimscraperlib.zim import metadata
        from zimscraperlib.zim.creator import Creator
    except ImportError as ex:
        print(f"zimscraperlib is required to pack a ZIM ({ex}); "
              "install it in the environment running this script", file=sys.stderr)
        return 2
    try:
        from warc2zim.language import parse_language as _parse_language
    except Exception:  # pragma: no cover
        _parse_language = None

    lang = manifest.get("language") or "zho"
    if _parse_language is not None:
        try:
            lang = _parse_language(lang, allow_fallback=False)
        except Exception:
            lang = "zho"
    date_str = manifest.get("date") or dt.datetime.now(dt.UTC).date().isoformat()
    try:
        date_value = dt.date.fromisoformat(date_str)
    except ValueError:
        date_value = dt.datetime.now(dt.UTC).date()

    illustration = DEFAULT_ILLUSTRATION
    if args.illustration:
        try:
            illustration = args.illustration.read_bytes()
        except OSError as ex:
            print(f"cannot read --illustration {args.illustration}: {ex}", file=sys.stderr)
            return 2
    elif manifest.get("illustration_sha256"):
        want = manifest["illustration_sha256"]
        match = next((e for e in entries if e[6] == want), None)
        if match is None:
            print(f"illustration_sha256 {want!r} has no matching item in spool; "
                  "pass --illustration instead", file=sys.stderr)
            return 2
        illustration = read_pack_range(pack_path, match[4], match[5])

    std = metadata.StandardMetadataList(
        Name=metadata.NameMetadata(manifest["name"]),
        Language=metadata.LanguageMetadata(lang.split(",")),
        Title=metadata.TitleMetadata(manifest["title"] or "Untitled"),
        Description=metadata.DescriptionMetadata(manifest.get("description") or "-"),
        LongDescription=(
            metadata.LongDescriptionMetadata(manifest["long_description"])
            if manifest.get("long_description")
            else None
        ),
        Creator=metadata.CreatorMetadata(manifest.get("creator") or "-"),
        Publisher=metadata.PublisherMetadata(manifest.get("publisher") or "openZIM"),
        Date=metadata.DateMetadata(date_value),
        Illustration_48x48_at_1=metadata.DefaultIllustrationMetadata(illustration),
        Tags=metadata.TagsMetadata(manifest.get("tags") or ["_ftindex:yes", "_category:other"]),
        Scraper=metadata.ScraperMetadata(manifest.get("scraper") or "scp-offline-go-rewrite"),
    )

    creator = Creator(tmp_path, main_path=manifest["main_path"])
    # zimscraperlib exposes libzim's configClusterSize as config_clustersize;
    # accept the camelCase spelling too, and fail before start() if neither
    # exists in the installed version.
    config_clustersize = (
        getattr(creator, "config_clustersize", None)
        or getattr(creator, "configClusterSize", None)
    )
    if config_clustersize is None:
        print("libzim Creator has no config_clustersize method; "
              "cannot apply --cluster-size", file=sys.stderr)
        return 2
    try:
        config_clustersize(cluster_size)
    except Exception as ex:
        print(f"libzim rejected cluster size {cluster_size}: {ex}", file=sys.stderr)
        return 2
    print(f"cluster_size={cluster_size} bytes")
    if args.workers > 0:
        creator.config_nbworkers(args.workers)
    creator.config_metadata(std)
    if manifest.get("x_content_date"):
        creator.config_metadata(
            std_metadata=[],
            extra_metadata=[metadata.XCustomTextMetadata("X-ContentDate", manifest["x_content_date"])],
            fail_on_missing_prefix_in_extras=False,
        )

    # Convert WOFF1 fonts in parallel before libzim starts its worker threads.
    # fontTools' WOFF2 glyf transform is pure-Python and can take minutes for
    # large CJK fonts, so converting 5k fonts serially during add_item_for
    # stalls packing for hours. Key by spool range so exact duplicates are
    # converted only once; the conversion itself is deterministic.
    woff_converted_data = {}
    absolute_pack = str(pack_path.resolve())
    if args.convert_woff:
        unique_woff = {}
        for item in entries:
            if _effective_mimetype(item) in _WOFF_MIMETYPES:
                unique_woff.setdefault((item[4], item[5]), item)
        if unique_woff:
            import concurrent.futures
            import multiprocessing

            woff_workers = min(64, max(1, os.cpu_count() or 1))
            print(
                f"prefetch WOFF2: items={len(unique_woff)} workers={woff_workers}",
                flush=True,
            )
            tasks = [(absolute_pack, offset, size) for offset, size in unique_woff]
            executor_kwargs = {"max_workers": woff_workers}
            if "fork" in multiprocessing.get_all_start_methods():
                # Default became forkserver on Python 3.14, which resets the
                # connection for this script; fork is safe here because we
                # run before libzim starts its worker threads.
                executor_kwargs["mp_context"] = multiprocessing.get_context("fork")
            with concurrent.futures.ProcessPoolExecutor(
                **executor_kwargs
            ) as executor:
                results = executor.map(_convert_woff_worker, tasks, chunksize=4)
                for key, converted in zip(unique_woff, results):
                    if converted is not None:
                        woff_converted_data[key] = converted
            print(
                f"prefetch WOFF2 done: converted={len(woff_converted_data)} "
                f"kept={len(unique_woff) - len(woff_converted_data)}",
                flush=True,
            )

    pdf_optimized_data = {}
    if args.optimize_pdf and pdf_keys:
        import shutil

        if shutil.which(args.gs_binary):
            import concurrent.futures

            keys = sorted(pdf_keys)
            pdf_workers = min(4, len(keys))
            print(
                f"prefetch PDF optimize: items={len(keys)} workers={pdf_workers} "
                f"gs={args.gs_binary} preset=/prepress",
                flush=True,
            )
            tasks = [
                (absolute_pack, offset, size, args.gs_binary)
                for offset, size in keys
            ]
            with concurrent.futures.ThreadPoolExecutor(
                max_workers=pdf_workers
            ) as executor:
                results = list(executor.map(_optimize_pdf_worker, tasks))
            for key, converted in zip(keys, results):
                if converted is not None:
                    pdf_optimized_data[key] = converted
            print(
                f"prefetch PDF optimize done: converted={len(pdf_optimized_data)} "
                f"kept={len(keys) - len(pdf_optimized_data)}",
                flush=True,
            )
        else:
            print(
                f"prefetch PDF optimize skipped: {args.gs_binary!r} not found",
                flush=True,
            )

    creator.start()

    add_item = creator.add_item_for
    fd = os.open(pack_path, os.O_RDONLY)
    try:
        try:
            # Static JS assets (wombat.js, wombatSetup.js, __wb_module_decl.js).
            for item in sorted(
                importlib.resources.files("zimscraperlib.rewriting.statics").iterdir(),
                key=lambda p: p.name,
            ):
                if not item.is_file() or item.suffix != ".js":
                    continue
                with importlib.resources.as_file(item) as file_path:
                    content = file_path.read_bytes()
                mime = mimetypes.guess_type(item.name)[0] or "application/javascript"
                add_item(
                    f"_zim_static/{item.name}",
                    None,
                    content=content,
                    mimetype=mime,
                    is_front=False,
                    auto_index=False,
                    should_compress=should_compress(mime, item.name),
                )

            if args.custom_css:
                add_item(
                    "_zim_static/custom.css",
                    None,
                    content=custom_css_bytes,
                    mimetype="text/css",
                    is_front=False,
                    auto_index=False,
                    should_compress=True,
                )

            # Read only the current item's bytes from the pack file (one
            # pread for regular files); never load the whole pack. The last
            # range is cached so consecutive deduplicated entries sharing an
            # offset cost no extra I/O.
            last_key = None
            last_data = b""

            def item_data(item):
                nonlocal last_key, last_data
                key = (item[4], item[5])
                if key != last_key:
                    last_data = read_at(fd, item[4], item[5])
                    last_key = key
                return last_data

            # Deterministic packing order + media dedup planning. The
            # fingerprint closure reuses item_data's one-range cache, so a
            # kept image is not re-read when it is written below.
            kept_items, extra_redirects = plan_pack_items(
                entries,
                dedup_enabled=not args.no_image_dedup,
                fingerprint_for=lambda item: compute_dhash(item_data(item)),
            )
            woff_seen = 0
            woff_converted_count = 0
            woff_saved = 0
            pdf_optimized_count = 0
            pdf_saved = 0
            for item_tuple in kept_items:
                path, title, mimetype, front = item_tuple[:4]
                data = item_data(item_tuple)
                if (
                    args.convert_woff
                    and _effective_mimetype(item_tuple) in _WOFF_MIMETYPES
                    and data[:4] == b"wOFF"
                ):
                    woff_seen += 1
                    converted = woff_converted_data.get((item_tuple[4], item_tuple[5]))
                    if converted is not None:
                        woff_converted_count += 1
                        woff_saved += len(data) - len(converted)
                        data = converted
                        mimetype = "font/woff2"
                pdf_key = (item_tuple[4], item_tuple[5])
                if args.optimize_pdf and pdf_key in pdf_optimized_data:
                    converted_pdf = pdf_optimized_data[pdf_key]
                    pdf_optimized_count += 1
                    pdf_saved += len(data) - len(converted_pdf)
                    data = converted_pdf
                    mimetype = "application/pdf"
                add_item(
                    path,
                    title,
                    content=data,
                    mimetype=mimetype,
                    is_front=front,
                    auto_index=True,
                    should_compress=should_compress(mimetype, path),
                )
            for full_path, woff2_path, source_name in full_font_items:
                full_data = woff2_path.read_bytes()
                add_item(
                    full_path,
                    None,
                    content=full_data,
                    mimetype="font/woff2",
                    is_front=False,
                    auto_index=True,
                    should_compress=False,
                )
            if full_font_items:
                print(f"full font items written: {len(full_font_items)}", flush=True)

            if woff_seen:
                print(
                    f"woff2 upgrade: converted={woff_converted_count} "
                    f"kept={woff_seen - woff_converted_count} saved={woff_saved} bytes",
                    flush=True,
                )
            if pdf_optimized_count:
                print(
                    f"pdf optimize: converted={pdf_optimized_count} "
                    f"saved={pdf_saved} bytes",
                    flush=True,
                )

            for path, target in resolve_redirect_targets(redirects, extra_redirects):
                creator.add_redirect(path, target, is_front=False)
            for path, target in extra_redirects:
                creator.add_redirect(path, target, is_front=False)

            creator.finish()
        except Exception:
            try:
                creator.finish()
            except Exception:
                pass
            raise
    finally:
        os.close(fd)

    if tmp_path.exists():
        tmp_path.replace(final_path)
    print(f"packed {final_path}: {len(kept_items) + len(full_font_items)} items, "
          f"{len(redirects) + len(extra_redirects)} redirects "
          f"({len(extra_redirects)} deduped media), "
          f"full_fonts={len(full_font_items)}, "
          f"cluster_size={cluster_size} bytes")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
