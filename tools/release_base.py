#!/usr/bin/env python3
"""Use the published Windows portable ZIP as the base of the macOS app.

The original game archive and the generated/ data are not in Git, but the published ZIP contains the files
built from them. Its size and hash are pinned, so it does not matter which repository it is downloaded from.
"""

from __future__ import annotations

import hashlib
import io
import os
import re
import shutil
import subprocess
import time
import urllib.error
import urllib.request
import zipfile
from pathlib import Path, PurePosixPath

REPO = Path(__file__).resolve().parent.parent

# Update these together when a new release becomes the base.
BASE_VERSION = "6.0.5"
WINDOWS_ZIP = "legeclo-win64-portable.zip"
WINDOWS_ZIP_SIZE = 198_205_427
WINDOWS_ZIP_SHA256 = "089f29bdfc806eb356de6769bcf73bc60f04a8abe8aac40f69af7fe9803d76ed"

LOCALES = ("ja", "zh-TW", "en", "zh-CN")
CORE_DATA_ENTRY = "offline/core_data.zip"
SEED_ENTRY = "offline_seed/full_max_user_data.json"

# Data scripts whose changes since the base release are applied to its data by core_data_changes(). The SHA-256
# identifies the covered version of the script, so that the build reports any further change.
COVERED_SCRIPTS = {
    "tools/build_server_seed.py": "4572d88253b4d5d3812377490d7b38685ae1531eb1fdd5563ae473ba8e5015cc",
}


def release_repo() -> str:
    """Return owner/name of the GitHub repository that published the base release.

    LEGECLO_RELEASE_REPO wins, then GITHUB_REPOSITORY (set by GitHub Actions), then the upstream or origin remote.
    """
    for key in ("LEGECLO_RELEASE_REPO", "GITHUB_REPOSITORY"):
        value = os.environ.get(key, "").strip()
        if value:
            if not re.fullmatch(r"[\w.-]+/[\w.-]+", value):
                raise RuntimeError(f"{key} must look like owner/name, got {value!r}")
            return value
    for remote in ("upstream", "origin"):
        cmd = ["git", "-C", str(REPO), "remote", "get-url", remote]
        res = subprocess.run(cmd, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=15, check=False)
        m = re.search(r"github\.com[:/]([\w.-]+/[\w.-]+?)(?:\.git)?/?$", res.stdout.strip())
        if m:
            return m.group(1)
    raise RuntimeError("No GitHub remote found. Set LEGECLO_RELEASE_REPO=owner/name.")


def _is_base_zip(path: Path) -> bool:
    if path.stat().st_size != WINDOWS_ZIP_SIZE:
        return False
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest() == WINDOWS_ZIP_SHA256


def fetch_windows_zip() -> Path:
    """Return the verified base ZIP from out/release_base/, downloading it when it is not there yet."""
    cached = REPO / "out" / "release_base" / f"v{BASE_VERSION}" / WINDOWS_ZIP
    if cached.is_file():
        if _is_base_zip(cached):
            return cached
        raise RuntimeError(f"{cached} is not the published v{BASE_VERSION} file. Delete it to download it again.")

    url = f"https://github.com/{release_repo()}/releases/download/v{BASE_VERSION}/{WINDOWS_ZIP}"
    print(f"[base] Downloading {url} ({WINDOWS_ZIP_SIZE:,} B)", flush=True)
    cached.parent.mkdir(parents=True, exist_ok=True)
    part = cached.with_name(cached.name + ".part")
    try:
        with urllib.request.urlopen(url, timeout=60) as resp, open(part, "wb") as out:
            shutil.copyfileobj(resp, out, 1 << 20)
        if not _is_base_zip(part):
            raise RuntimeError(f"{url} does not match the pinned size and SHA-256")
        part.replace(cached)
    except urllib.error.HTTPError as exc:
        raise RuntimeError(
            f"{url} answered HTTP {exc.code}. A fork has no releases of its own: set LEGECLO_RELEASE_REPO=owner/name "
            f"to the repository that published v{BASE_VERSION}, or put the file at {cached}"
        ) from exc
    finally:
        part.unlink(missing_ok=True)
    return cached


def list_files(zf: zipfile.ZipFile) -> dict[str, zipfile.ZipInfo]:
    """Map each file to its entry, without the top-level folder. Rejects paths that could leave the target."""
    out = {}
    for info in zf.infolist():
        if info.is_dir():
            continue
        name = info.filename
        parts = PurePosixPath(name).parts
        is_link = (info.external_attr >> 16) & 0o170000 == 0o120000
        if name.startswith("/") or "\\" in name or ":" in name or ".." in parts or is_link or len(parts) < 2:
            raise RuntimeError(f"Unexpected path in {zf.filename}: {name!r}")
        out["/".join(parts[1:])] = info
    return out


def extract_game(base_zip: Path, out_dir: Path, skip: set[str]):
    """Unpack the game files with their original dates, so that an app update can recognize unchanged files."""
    with zipfile.ZipFile(base_zip) as zf:
        files = {rel: info for rel, info in list_files(zf).items() if rel not in skip}
        for rel, info in files.items():
            dst = out_dir / rel
            dst.parent.mkdir(parents=True, exist_ok=True)
            with zf.open(info) as src, open(dst, "wb") as out:
                shutil.copyfileobj(src, out, 1 << 20)
            stamp = time.mktime(info.date_time + (0, 0, -1))
            os.utime(dst, (stamp, stamp))
    print(f"[base] Unpacked {len(files)} files of v{BASE_VERSION}", flush=True)


def is_covered(script: str) -> bool:
    """Whether core_data_changes() applies everything that changed in this data script."""
    path = REPO / script
    return path.is_file() and hashlib.sha256(path.read_bytes()).hexdigest() == COVERED_SCRIPTS.get(script)


def open_core_data(base_zip: Path) -> zipfile.ZipFile:
    """Open the core_data.zip of the base release."""
    with zipfile.ZipFile(base_zip) as zf:
        # Read it into memory first: seeking inside a compressed entry would decompress it again and again.
        return zipfile.ZipFile(io.BytesIO(zf.read(list_files(zf)[CORE_DATA_ENTRY])))


def core_data_changes(base: zipfile.ZipFile) -> dict[str, bytes]:
    """Return the entries of the base release's core_data.zip that this repository changes, with their new content."""
    changes = {
        f"offline_locales/{lang}/console.json": (REPO / "locales" / lang / "console.json").read_bytes()
        for lang in LOCALES
    }
    # The tower has 80 floors, but v6.0.5 starts the maxed account with 100.
    seed = base.read(SEED_ENTRY)
    old, new = b'"HighestFloor":100,', b'"HighestFloor":80,'
    if seed.count(old) != 1:
        raise RuntimeError(f"{SEED_ENTRY} has no tower with 100 floors. Remove this change if the base is already correct.")
    changes[SEED_ENTRY] = seed.replace(old, new)
    return changes


def write_core_data(base_zip: Path, out_zip: Path):
    """Write the core_data.zip of the base release with the changes of this repository."""
    out_zip.parent.mkdir(parents=True, exist_ok=True)
    with open_core_data(base_zip) as src, zipfile.ZipFile(out_zip, "w") as dst:
        changes = core_data_changes(src)
        missing = set(changes) - set(src.namelist())
        if missing:
            raise RuntimeError(f"core_data.zip has no entry to replace: {sorted(missing)}")
        for info in src.infolist():
            copy = zipfile.ZipInfo(info.filename, info.date_time)
            copy.compress_type = info.compress_type
            copy.external_attr = info.external_attr
            data = changes[info.filename] if info.filename in changes else src.read(info)
            dst.writestr(copy, data, compresslevel=6)
    print(f"[base] Wrote {out_zip.name} with {len(changes)} entries changed by this repository", flush=True)
