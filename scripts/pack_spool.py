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
import json
import mimetypes
import os
import pathlib
import sys

DEFAULT_ILLUSTRATION = base64.b64decode(
    "iVBORw0KGgoAAAANSUhEUgAAADAAAAAwAQMAAABtzGvEAAAAGXRFWHRTb2Z0d2FyZQBB"
    "ZG9iZSBJbWFnZVJlYWR5ccllPAAAAANQTFRFR3BMgvrS0gAAAAF0Uk5TAEDm2GYAAAAN"
    "SURBVBjTY2AYBdQEAAFQAAGn4toWAAAAAElFTkSuQmCC"
)

EXPECTED_FORMAT = 2


class SpoolError(ValueError):
    """Malformed/incomplete spool; reported before libzim is started."""


# A validated item is kept as a plain tuple to keep the 200k-entry pack loop
# allocation-light: (path, title|None, mimetype, front, blob_offset, size, sha256)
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
                items.append(
                    (path, title or None, mimetype or "application/octet-stream",
                     front, offset, size, sha256)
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


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("spool", type=pathlib.Path)
    ap.add_argument("output", type=pathlib.Path)
    ap.add_argument("--zim-file", default="scp-wiki-cn.zim")
    ap.add_argument("--custom-css", type=pathlib.Path)
    ap.add_argument("--illustration", type=pathlib.Path)
    ap.add_argument("--workers", type=int, default=min(12, os.cpu_count() or 4))
    ap.add_argument("--overwrite", action="store_true")
    args = ap.parse_args()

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

    custom_css_bytes = None
    if args.custom_css:
        try:
            custom_css_bytes = args.custom_css.read_bytes()
        except OSError as ex:
            print(f"cannot read --custom-css {args.custom_css}: {ex}", file=sys.stderr)
            return 2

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
    if args.workers > 0:
        creator.config_nbworkers(args.workers)
    creator.config_metadata(std)
    if manifest.get("x_content_date"):
        creator.config_metadata(
            std_metadata=[],
            extra_metadata=[metadata.XCustomTextMetadata("X-ContentDate", manifest["x_content_date"])],
            fail_on_missing_prefix_in_extras=False,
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
                )

            if args.custom_css:
                add_item(
                    "_zim_static/custom.css",
                    None,
                    content=custom_css_bytes,
                    mimetype="text/css",
                    is_front=False,
                    auto_index=False,
                )

            # Read only the current item's bytes from the pack file (one
            # pread for regular files); never load the whole pack. The last
            # range is cached so consecutive deduplicated entries sharing an
            # offset cost no extra I/O.
            last_key = None
            last_data = b""
            for path, title, mimetype, front, offset, size, _sha in entries:
                key = (offset, size)
                if key == last_key:
                    data = last_data
                else:
                    data = read_at(fd, offset, size)
                    last_key = key
                    last_data = data
                add_item(
                    path,
                    title,
                    content=data,
                    mimetype=mimetype,
                    is_front=front,
                    auto_index=True,
                )

            for path, target in redirects:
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
    print(f"packed {final_path}: {len(entries)} items, {len(redirects)} redirects")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
