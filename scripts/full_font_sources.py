#!/usr/bin/env python3
"""Download and prepare optional full-font replacements from direct URLs.

`scripts/full_font_sources.json` is a deliberately small, hand-maintained
manifest of verified full fonts. Each entry records a font name, a stable
direct URL, optional archive/member information, and the source URLs of the
font slices it replaces. Resolution is best-effort: when a font is absent
from the manifest, the packer keeps the sliced fonts already in the spool.
"""
from __future__ import annotations

import hashlib
import json
import os
import pathlib
import re
import shutil
import subprocess
import tempfile
import urllib.parse
import urllib.request
import zipfile

DEFAULT_SOURCES_PATH = pathlib.Path(__file__).resolve().parent / "full_font_sources.json"
_FONT_EXTENSIONS = (".ttf", ".otf", ".woff", ".woff2", ".ttc")
_ARCHIVE_KINDS = {"zip", "7z", "rar"}
_FONT_MAGICS = (
    b"\x00\x01\x00\x00",
    b"OTTO",
    b"true",
    b"typ1",
    b"wOFF",
    b"wOF2",
    b"ttcf",
)


class FullFontSourceError(RuntimeError):
    """A manifest entry or a downloaded full font could not be prepared."""


def _require_nonempty_str(value, where: str) -> str:
    if not isinstance(value, str) or not value.strip():
        raise FullFontSourceError(f"{where}: expected a non-empty string")
    return value


def load_full_font_sources(path=DEFAULT_SOURCES_PATH):
    """Load and validate the hand-maintained direct-link manifest."""
    path = pathlib.Path(path)
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, UnicodeDecodeError, json.JSONDecodeError) as ex:
        raise FullFontSourceError(f"cannot read full-font manifest {path}: {ex}") from None
    if not isinstance(data, dict) or data.get("version") != 1:
        raise FullFontSourceError(
            f"{path}: expected object with version=1 and fonts list")
    fonts = data.get("fonts")
    if not isinstance(fonts, list):
        raise FullFontSourceError(f"{path}: missing fonts list")
    out = []
    seen_names = set()
    for index, raw in enumerate(fonts, 1):
        where = f"{path}:fonts[{index}]"
        if not isinstance(raw, dict):
            raise FullFontSourceError(f"{where}: expected object")
        name = _require_nonempty_str(raw.get("name"), where + ".name")
        if name in seen_names:
            raise FullFontSourceError(f"{where}: duplicate name {name!r}")
        seen_names.add(name)
        url = _require_nonempty_str(raw.get("url"), where + ".url")
        if not re.match(r"^(?:https?|file)://", url):
            raise FullFontSourceError(f"{where}: unsupported URL: {url!r}")
        archive = raw.get("archive")
        if archive is not None and archive not in _ARCHIVE_KINDS:
            raise FullFontSourceError(
                f"{where}: archive must be null, zip, 7z or rar")
        member = raw.get("member")
        if member is not None and (not isinstance(member, str) or not member.strip()):
            raise FullFontSourceError(f"{where}: member must be a non-empty string or null")
        sha256 = raw.get("sha256")
        if sha256 is not None and (not isinstance(sha256, str) or not re.fullmatch(r"[0-9a-fA-F]{64}", sha256)):
            raise FullFontSourceError(f"{where}: sha256 must be 64 hex characters or null")
        prefixes = raw.get("slice_url_prefixes", [])
        if not isinstance(prefixes, list) or any(
                not isinstance(prefix, str) or not prefix for prefix in prefixes):
            raise FullFontSourceError(f"{where}: slice_url_prefixes must be a list of non-empty strings")
        font_number = raw.get("font_number")
        if font_number is not None and (
                isinstance(font_number, bool) or not isinstance(font_number, int) or font_number < 0):
            raise FullFontSourceError(f"{where}: font_number must be a non-negative integer or null")
        out.append({
            "name": name,
            "url": url,
            "archive": archive,
            "member": member,
            "format": raw.get("format"),
            "sha256": sha256.lower() if sha256 else None,
            "license": raw.get("license"),
            "slice_url_prefixes": list(prefixes),
            "font_number": font_number,
        })
    return out


def _is_font_item(item) -> bool:
    if not isinstance(item, (tuple, list)) or len(item) < 6:
        return False
    path = str(item[0] or "")
    mimetype = str(item[2] or "").lower().split(";", 1)[0]
    if mimetype.startswith("font/") or "font" in mimetype:
        return True
    return path.lower().split("?", 1)[0].endswith(_FONT_EXTENSIONS)


def _item_source_url(item) -> str:
    if isinstance(item, (tuple, list)) and len(item) > 7 and item[7]:
        return str(item[7])
    return ""


_JSDELIVR_MIRRORS = (
    "fastly.jsdelivr.net",
    "gcore.jsdelivr.net",
    "testingcf.jsdelivr.net",
    "quantil.jsdelivr.net",
)


def _normalize_jsdelivr_text(text: str) -> str:
    """Treat jsDelivr mirrors as the same host for slice matching."""
    for host in _JSDELIVR_MIRRORS:
        text = text.replace(host, "cdn.jsdelivr.net")
    return text


def source_slug(source) -> str:
    return _safe_filename(source["name"], hashlib.sha1(
        source["name"].encode("utf-8")).hexdigest()[:10])


def matching_font_entries(entries, source):
    """Return font items from the spool that belong to this full font."""
    prefixes = source.get("slice_url_prefixes") or []
    prefixes = [_normalize_jsdelivr_text(prefix) for prefix in prefixes]
    if not prefixes:
        return []
    matched = []
    for item in entries:
        if not _is_font_item(item):
            continue
        haystacks = (_normalize_jsdelivr_text(_item_source_url(item)),
                     _normalize_jsdelivr_text(str(item[0] or "")))
        if any(prefix in text for prefix in prefixes for text in haystacks if text):
            matched.append(item)
    return matched


def source_matches_entries(source, entries) -> bool:
    """Whether the spool contains font slices belonging to this source."""
    return bool(matching_font_entries(entries, source))


def _read_pack_range(pack_path: pathlib.Path, offset: int, size: int) -> bytes:
    with open(pack_path, "rb") as fh:
        fh.seek(offset)
        data = fh.read(size)
    if len(data) != size:
        raise FullFontSourceError(
            f"short read from {pack_path}: wanted {size}, got {len(data)}")
    return data


def _font_cmap_bytes(data: bytes, font_number=None):
    # Lazy import so the manifest/download tests still work in minimal envs.
    import io
    from fontTools.ttLib import TTFont

    kwargs = {}
    if font_number is not None:
        kwargs["fontNumber"] = font_number
    ft = TTFont(io.BytesIO(data), lazy=True,
                recalcBBoxes=False, recalcTimestamp=False, **kwargs)
    try:
        return set((ft.getBestCmap() or {}).keys())
    finally:
        ft.close()


def slice_cmap_union(matched_entries, pack_path) -> set:
    """Compute the union of raw cmap codepoints of matched spool slices."""
    union = set()
    for item in matched_entries:
        offset, size = item[4], item[5]
        if size <= 0:
            continue
        data = _read_pack_range(pack_path, offset, size)
        try:
            union |= _font_cmap_bytes(data)
        except Exception as ex:
            raise FullFontSourceError(
                f"cannot read slice cmap for {item[0]}: {ex}") from None
    return union


def _glyph_has_ink(font, glyph_set, glyph_name) -> bool:
    if not glyph_name or glyph_name == ".notdef":
        return False
    try:
        from fontTools.pens.boundsPen import BoundsPen

        pen = BoundsPen(glyph_set)
        glyph_set[glyph_name].draw(pen)
        return pen.bounds is not None
    except Exception:
        # If a glyph cannot be inspected, keep the conservative answer so a
        # real visible glyph is never silently dropped.
        return True


def _missing_visible_codepoints(matched_entries, pack_path, missing) -> set:
    """Return subset of missing codepoints that have visible glyph ink.

    Control characters, NBSP/space and other empty-outline mappings are not
    visual requirements; requiring them would reject an otherwise complete
    full font because a subsetter preserved blank cmap entries.
    """
    pending = set(missing)
    if not pending:
        return set()
    visible = set()
    for item in matched_entries:
        if not pending:
            break
        offset, size = item[4], item[5]
        if size <= 0:
            continue
        data = _read_pack_range(pack_path, offset, size)
        try:
            import io
            from fontTools.ttLib import TTFont

            ft = TTFont(io.BytesIO(data), lazy=True,
                        recalcBBoxes=False, recalcTimestamp=False)
        except Exception as ex:
            raise FullFontSourceError(
                f"cannot inspect slice glyphs for {item[0]}: {ex}") from None
        try:
            cmap = ft.getBestCmap() or {}
            common = pending & set(cmap)
            if not common:
                continue
            glyph_set = ft.getGlyphSet()
            for cp in list(common):
                if _glyph_has_ink(ft, glyph_set, cmap.get(cp)):
                    visible.add(cp)
                    pending.discard(cp)
        finally:
            ft.close()
    return visible


def visible_missing_codepoints(source, prepared_path, matched_entries,
                               pack_path) -> set:
    """Return slice codepoints that are visibly missing from ``source``."""
    prepared_path = pathlib.Path(prepared_path)
    source_data = prepared_path.read_bytes()
    if not _font_magic_ok(source_data[:4]):
        raise FullFontSourceError(f"{source['name']}: source is not a font")
    source_cmap = _font_cmap_bytes(source_data, source.get("font_number"))
    slice_union = slice_cmap_union(matched_entries, pack_path)
    missing = slice_union - source_cmap
    if not missing:
        return set()
    return _missing_visible_codepoints(matched_entries, pack_path, missing)


def _find_woff2_compress(explicit=None):
    if explicit:
        path = pathlib.Path(explicit)
        if path.is_file() and os.access(path, os.X_OK):
            return str(path)
        raise FullFontSourceError(f"woff2_compress not executable: {explicit}")
    env_path = os.environ.get("WOFF2_COMPRESS")
    if env_path:
        path = pathlib.Path(env_path)
        if path.is_file() and os.access(path, os.X_OK):
            return str(path)
    found = shutil.which("woff2_compress")
    return found


def _convert_with_woff2_compress(prepared_path, woff2_compress):
    with tempfile.TemporaryDirectory(prefix="woff2-convert-") as tmpdir:
        root = pathlib.Path(tmpdir)
        input_path = root / ("font" + prepared_path.suffix)
        shutil.copyfile(prepared_path, input_path)
        result = subprocess.run(
            [woff2_compress, str(input_path)],
            stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True,
            timeout=1800)
        output = input_path.with_suffix(".woff2")
        if result.returncode != 0 or not output.is_file():
            raise FullFontSourceError(
                f"woff2_compress failed: {result.stderr.strip()[:200]}")
        return output.read_bytes()


def convert_source_to_woff2(source, prepared_path, cache_dir,
                            woff2_compress=None):
    """Convert an already extracted source font to a cached WOFF2 file."""
    prepared_path = pathlib.Path(prepared_path)
    cache_dir = pathlib.Path(cache_dir)
    slug = source_slug(source)
    source_data_sha = source.get("sha256") or hashlib.sha256(
        prepared_path.read_bytes()).hexdigest()[:16]
    woff2_dir = cache_dir / "full-fonts-woff2"
    woff2_dir.mkdir(parents=True, exist_ok=True)
    woff2_path = woff2_dir / f"{slug}-{source_data_sha[:16]}.woff2"
    if woff2_path.is_file() and woff2_path.stat().st_size > 0:
        return woff2_path
    converted = None
    font_number = source.get("font_number")
    encoder = None
    if prepared_path.suffix.lower() != ".ttc" and (font_number is None or font_number == 0):
        encoder = _find_woff2_compress(woff2_compress)
    if encoder:
        try:
            converted = _convert_with_woff2_compress(prepared_path, encoder)
        except Exception as ex:
            raise FullFontSourceError(
                f"{source['name']}: WOFF2 encoder failed: {ex}") from None
    else:
        try:
            import io
            from fontTools.ttLib import TTFont

            font = TTFont(prepared_path, lazy=False,
                          recalcBBoxes=False, recalcTimestamp=False,
                          fontNumber=font_number or 0)
            font.flavor = "woff2"
            output = io.BytesIO()
            font.save(output)
            converted = output.getvalue()
        except Exception as ex:
            raise FullFontSourceError(
                f"{source['name']}: WOFF2 conversion failed: {ex}") from None
    if not converted or not converted.startswith(b"wOF2"):
        raise FullFontSourceError(
            f"{source['name']}: conversion did not produce WOFF2")
    tmp = woff2_path.with_name(woff2_path.name + ".part")
    tmp.write_bytes(converted)
    os.replace(tmp, woff2_path)
    return woff2_path


def prepare_woff2_replacement(source, prepared_path, matched_entries, pack_path,
                              cache_dir, woff2_compress=None):
    """Verify coverage against slices, then cache a WOFF2 version of source.

    Returns ``(woff2_path, slice_bytes, woff2_bytes)``. Raises
    FullFontSourceError when the source does not cover all visible slice
    codepoints or no encoder can convert it; callers then keep the slices.
    """
    prepared_path = pathlib.Path(prepared_path)
    cache_dir = pathlib.Path(cache_dir)
    missing = visible_missing_codepoints(
        source, prepared_path, matched_entries, pack_path)
    if missing:
        sample = ", ".join(f"U+{cp:04X}" for cp in sorted(missing)[:8])
        raise FullFontSourceError(
            f"{source['name']}: source misses {len(missing)} visible slice "
            f"codepoints ({sample})")
    woff2_path = convert_source_to_woff2(
        source, prepared_path, cache_dir, woff2_compress=woff2_compress)
    woff2_bytes = woff2_path.stat().st_size
    slice_bytes = sum(item[5] for item in matched_entries)
    return woff2_path, slice_bytes, woff2_bytes


def needed_sources(entries, sources):
    """Return only manifest entries whose slice URLs occur in this spool."""
    return [source for source in sources if source_matches_entries(source, entries)]


def _sha256_file(path: pathlib.Path) -> str:
    digest = hashlib.sha256()
    with open(path, "rb") as fh:
        for chunk in iter(lambda: fh.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def _safe_filename(name: str, fallback: str) -> str:
    name = re.sub(r"[^0-9A-Za-z._-]+", "_", name).strip("._") or fallback
    return name[:140]


def _download_url(url: str, dest: pathlib.Path, fetcher=None, timeout=120):
    dest.parent.mkdir(parents=True, exist_ok=True)
    tmp = dest.with_name(dest.name + ".part")
    try:
        tmp.unlink(missing_ok=True)
    except OSError:
        pass
    try:
        if fetcher is not None:
            fetcher(url, tmp)
        else:
            request = urllib.request.Request(
                url, headers={"User-Agent": "scp-offline-font-fetch/1"})
            with urllib.request.urlopen(request, timeout=timeout) as response:
                with open(tmp, "wb") as out:
                    shutil.copyfileobj(response, out, length=1024 * 1024)
        if not tmp.exists() or tmp.stat().st_size == 0:
            raise FullFontSourceError("download produced an empty file")
        os.replace(tmp, dest)
    finally:
        try:
            tmp.unlink(missing_ok=True)
        except OSError:
            pass


def _font_magic_ok(data: bytes) -> bool:
    return len(data) >= 4 and data[:4] in _FONT_MAGICS


def _find_archive_member(names, source):
    member = source.get("member")
    if member in names:
        return member
    if member:
        base = pathlib.PurePosixPath(member).name
        matches = [name for name in names
                   if name.lower().endswith("/" + base.lower()) or name.lower() == base.lower()]
        if len(matches) == 1:
            return matches[0]
        # Some archives use non-UTF-8 names; fall back to font extension
        # matching when the requested basename is an ASCII font filename.
        if not matches:
            suffix = pathlib.PurePosixPath(base).suffix.lower()
            ext_matches = [name for name in names if name.lower().endswith(suffix)]
            if len(ext_matches) == 1:
                return ext_matches[0]
    raise FullFontSourceError(
        f"{source['name']}: archive member {member!r} not found")


def _extract_zip_member(archive_path: pathlib.Path, source, dest: pathlib.Path):
    try:
        with zipfile.ZipFile(archive_path) as zf:
            member = _find_archive_member(zf.namelist(), source)
            data = zf.read(member)
    except (OSError, zipfile.BadZipFile, KeyError) as ex:
        raise FullFontSourceError(f"{source['name']}: cannot read zip: {ex}") from None
    if not _font_magic_ok(data):
        raise FullFontSourceError(f"{source['name']}: member is not a font")
    dest.parent.mkdir(parents=True, exist_ok=True)
    tmp = dest.with_name(dest.name + ".part")
    tmp.write_bytes(data)
    os.replace(tmp, dest)


def _extract_7z_member(archive_path: pathlib.Path, source, dest: pathlib.Path):
    seven_zip = shutil.which("7z") or shutil.which("7zz")
    if not seven_zip:
        raise FullFontSourceError("7z executable is required for 7z/rar fonts")
    with tempfile.TemporaryDirectory(prefix="full-font-") as tmpdir:
        result = subprocess.run(
            [seven_zip, "x", "-y", f"-o{tmpdir}", str(archive_path)],
            stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True,
            timeout=600)
        if result.returncode != 0:
            raise FullFontSourceError(
                f"{source['name']}: 7z extraction failed: {result.stderr[:200]}")
        root = pathlib.Path(tmpdir)
        member = source.get("member")
        candidate = None
        if member:
            possible = root / member.lstrip("/")
            if possible.is_file():
                candidate = possible
            else:
                base = pathlib.PurePosixPath(member).name
                matches = [p for p in root.rglob("*") if p.is_file() and p.name == base]
                if len(matches) == 1:
                    candidate = matches[0]
        if candidate is None:
            fonts = [p for p in root.rglob("*")
                     if p.is_file() and p.suffix.lower() in _FONT_EXTENSIONS]
            if len(fonts) == 1:
                candidate = fonts[0]
        if candidate is None:
            raise FullFontSourceError(
                f"{source['name']}: archive member {member!r} not found")
        data = candidate.read_bytes()
        if not _font_magic_ok(data):
            raise FullFontSourceError(f"{source['name']}: member is not a font")
        dest.parent.mkdir(parents=True, exist_ok=True)
        tmp = dest.with_name(dest.name + ".part")
        tmp.write_bytes(data)
        os.replace(tmp, dest)


def prepare_source(source, cache_dir, fetcher=None):
    """Download/cache one manifest source and return the prepared font path."""
    cache_dir = pathlib.Path(cache_dir)
    slug = _safe_filename(source["name"], hashlib.sha1(
        source["name"].encode("utf-8")).hexdigest()[:10])
    url_name = _safe_filename(
        pathlib.PurePosixPath(urllib.parse.urlparse(source["url"]).path).name,
        "source")
    source_dir = cache_dir / "sources" / slug
    source_path = source_dir / url_name
    # A cached source is only trusted when its checksum matches.
    if source_path.exists() and source.get("sha256"):
        if _sha256_file(source_path) == source["sha256"]:
            pass
        else:
            source_path.unlink(missing_ok=True)
    if not source_path.exists():
        _download_url(source["url"], source_path, fetcher=fetcher)
        if source.get("sha256") and _sha256_file(source_path) != source["sha256"]:
            source_path.unlink(missing_ok=True)
            raise FullFontSourceError(
                f"{source['name']}: sha256 mismatch after download")
    archive = source.get("archive")
    if archive is None:
        with open(source_path, "rb") as fh:
            magic = fh.read(4)
        if magic not in _FONT_MAGICS:
            raise FullFontSourceError(f"{source['name']}: downloaded file is not a font")
        return source_path
    member_name = pathlib.PurePosixPath(source.get("member") or "font").name
    prepared_dir = cache_dir / "full-fonts" / slug
    prepared_path = prepared_dir / _safe_filename(member_name, "font")
    if prepared_path.exists() and prepared_path.stat().st_size > 0:
        try:
            if _font_magic_ok(prepared_path.read_bytes()[:4]):
                return prepared_path
        except OSError:
            pass
        prepared_path.unlink(missing_ok=True)
    if archive == "zip":
        _extract_zip_member(source_path, source, prepared_path)
    elif archive in ("7z", "rar"):
        _extract_7z_member(source_path, source, prepared_path)
    else:
        raise FullFontSourceError(f"{source['name']}: unsupported archive {archive!r}")
    return prepared_path


def ensure_needed_sources(entries, sources_path=DEFAULT_SOURCES_PATH,
                          cache_dir=None, fetcher=None, log=None):
    """Download every manifest font needed by the spool; return result records."""
    if cache_dir is None:
        cache_dir = pathlib.Path("data") / "font-cache"
    sources = load_full_font_sources(sources_path)
    needed = needed_sources(entries, sources)
    results = []
    for source in needed:
        try:
            path = prepare_source(source, cache_dir, fetcher=fetcher)
            record = {"name": source["name"], "url": source["url"],
                      "path": str(path), "error": None, "source": source}
            if log:
                log(f"full font ready: {source['name']} -> {path}")
        except Exception as ex:  # keep slice fallback available
            record = {"name": source["name"], "url": source["url"],
                      "path": None, "error": str(ex), "source": source}
            if log:
                log(f"full font unavailable: {source['name']}: {ex} (keeping slices)")
        results.append(record)
    return results
