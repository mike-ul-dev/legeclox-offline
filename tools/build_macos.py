#!/usr/bin/env python3
"""Build and check the macOS app and DMG (Apple Silicon, macOS 27 or later). Runs on a Mac only.

The app contains a native launcher and the Windows game files of the base release (see release_base.py).
The launcher downloads the Wine runtime that runs the game on its first start.
"""

from __future__ import annotations

import argparse
import os
import plistlib
import re
import shutil
import struct
import subprocess
import sys
import tempfile
import time
import zipfile
import zlib
from pathlib import Path

import build_windows
import release_base
from build_windows import REPO, run

APP_NAME = "Legend Clover X Offline"
BUNDLE_ID = "offline.legeclo.launcher"
EXECUTABLE = "LegecloOffline"
MIN_MACOS = "27.0"
DMG_NAME = "legeclo-macos-arm64.dmg"

# Must not be shipped: the hook would start this Windows launcher inside Wine.
WINDOWS_LAUNCHER = "offline/LegecloOffline.exe"

# The hook and the scripts that generate the game data. Their results come from the base release.
BASE_ONLY_SOURCES = [
    "windows_hook",
    "hook_common",
    "tools/build_asset_union.py",
    "tools/build_lcpacks.py",
    "tools/build_localized_metadata.py",
    "tools/build_localized_unity3d.py",
    "tools/build_master_i18n.py",
    "tools/build_server_seed.py",
    "tools/build_winr_overlay.py",
    "tools/patch_unity_fonts.py",
]


def source_version() -> str:
    """Return the version in the Go source, which has to match the base release the data comes from."""
    state_go = (REPO / "offline_core" / "state.go").read_text(encoding="utf-8")
    m = re.search(r'ReleaseVersion\s*=\s*"([^"]+)"', state_go)
    if not m:
        raise RuntimeError("ReleaseVersion not found in offline_core/state.go")
    if m.group(1) != release_base.BASE_VERSION:
        raise RuntimeError(
            f"The source is v{m.group(1)}, but tools/release_base.py still uses v{release_base.BASE_VERSION} as its "
            "base. Update the version, size and SHA-256 there."
        )
    return m.group(1)


def _warn(text: str):
    # GitHub Actions lists lines of this form on the summary page of the run.
    prefix = "::warning::" if os.environ.get("GITHUB_ACTIONS") == "true" else "[mac] WARNING: "
    print(prefix + text, flush=True)


def warn_about_base_only_changes():
    """Name the changes that reach the app only with the next base release."""
    tag = f"v{release_base.BASE_VERSION}"
    cmd = ["git", "-C", str(REPO), "diff", "--name-only", tag, "--", *BASE_ONLY_SOURCES]
    res = subprocess.run(cmd, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=30, check=False)
    if res.returncode != 0:  # for example in a shallow clone, which does not contain the tag
        _warn(f"cannot list the changes since {tag} that the app does not contain: {res.stderr.strip()}")
        return
    changed = [path for path in res.stdout.split() if not release_base.is_covered(path)]
    if changed:
        _warn(f"changed since {tag}, but the app still contains the old result: {', '.join(changed)}")


def build_launcher(out_bin: Path):
    # Go's build cache does not track MACOSX_DEPLOYMENT_TARGET, so the target goes into the flags.
    target = f"-mmacosx-version-min={MIN_MACOS}"
    env = os.environ | {
        "CGO_ENABLED": "1",
        "GOOS": "darwin",
        "GOARCH": "arm64",
        "CGO_CFLAGS": f"-O2 {target} -ffile-prefix-map={REPO}=.",
        "CGO_LDFLAGS": target,
    }
    out_bin.parent.mkdir(parents=True, exist_ok=True)
    go_bin = build_windows._find_go_bin()
    run([go_bin, "build", "-trimpath", "-ldflags=-s -w", "-o", out_bin, "./cmd/win_launcher"], cwd=REPO, env=env, timeout=600)


def build_icns(game_exe: Path, out_icns: Path):
    """Convert the game's own icon. Its largest image is 256 px, so there are no 512 px variants."""
    names = {
        16: ["icon_16x16"],
        32: ["icon_16x16@2x", "icon_32x32"],
        64: ["icon_32x32@2x"],
        128: ["icon_128x128"],
        256: ["icon_128x128@2x", "icon_256x256"],
    }
    with tempfile.TemporaryDirectory() as tmp_name:
        tmp = Path(tmp_name)
        ico = tmp / "game.ico"
        build_windows._extract_group_icon_to_ico(game_exe, ico, group_id=103)
        raw = ico.read_bytes()
        iconset = tmp / "AppIcon.iconset"
        iconset.mkdir()
        for i in range(struct.unpack_from("<H", raw, 4)[0]):
            entry = raw[6 + 16 * i : 22 + 16 * i]
            size, offset = struct.unpack_from("<II", entry, 8)
            single = tmp / "single.ico"
            single.write_bytes(struct.pack("<HHH", 0, 1, 1) + entry[:12] + struct.pack("<I", 22) + raw[offset : offset + size])
            for name in names.pop(entry[0] or 256, []):
                cmd = ["/usr/bin/sips", "-s", "format", "png", str(single), "--out", str(iconset / f"{name}.png")]
                subprocess.run(cmd, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, timeout=60, check=True)
        if names:
            raise RuntimeError(f"{game_exe.name} has no icon image of size {sorted(names)}")
        run(["/usr/bin/iconutil", "-c", "icns", iconset, "-o", out_icns])


def info_plist(version: str) -> dict:
    return {
        "CFBundleIdentifier": BUNDLE_ID,
        "CFBundleName": APP_NAME,
        "CFBundleDisplayName": APP_NAME,
        "CFBundleExecutable": EXECUTABLE,
        "CFBundleIconFile": "AppIcon",
        "CFBundlePackageType": "APPL",
        "CFBundleInfoDictionaryVersion": "6.0",
        "CFBundleShortVersionString": version,
        "CFBundleVersion": version,
        "CFBundleDevelopmentRegion": "en",
        # System panels follow these; the launcher's own texts come from the console locales.
        "CFBundleLocalizations": ["en", "ja", "zh-Hant", "zh-Hans"],
        "LSMinimumSystemVersion": MIN_MACOS,
        "LSArchitecturePriority": ["arm64"],
        "LSApplicationCategoryType": "public.app-category.role-playing-games",
        "NSHighResolutionCapable": True,
        "NSPrincipalClass": "NSApplication",
        # The launcher serves its own page on 127.0.0.1.
        "NSAppTransportSecurity": {"NSAllowsLocalNetworking": True},
        # The embedded server writes the saves, so the system must not end the app without asking.
        "NSSupportsAutomaticTermination": False,
        "NSSupportsSuddenTermination": False,
    }


def build_app(app: Path, base_zip: Path, version: str):
    contents = app / "Contents"
    game = contents / "Resources" / "game"
    if app.exists():
        shutil.rmtree(app)
    release_base.extract_game(base_zip, game, skip={WINDOWS_LAUNCHER, release_base.CORE_DATA_ENTRY})
    release_base.write_core_data(base_zip, game / release_base.CORE_DATA_ENTRY)
    build_launcher(contents / "MacOS" / EXECUTABLE)
    build_icns(game / "legeclox_cl.exe", contents / "Resources" / "AppIcon.icns")
    (contents / "Info.plist").write_bytes(plistlib.dumps(info_plist(version)))


def sign(path: Path, identity: str | None):
    """Sign ad hoc, or with a Developer ID and the options that notarization requires."""
    options = ["--options", "runtime", "--timestamp"] if identity else []
    run(["/usr/bin/codesign", "--force", "--sign", identity or "-", *options, path], timeout=600)


def _diskutil(*args, timeout: int):
    """Run diskutil, up to three times. It fails while the system is busy with a disk image, and at times never ends."""
    for pause in (5, 15, None):
        try:
            return run(["/usr/sbin/diskutil", *args], timeout=timeout)
        except (RuntimeError, subprocess.TimeoutExpired) as exc:
            if pause is None:
                raise
            print(f"[mac] Trying again in {pause} s: {exc}", flush=True)
            time.sleep(pause)


def build_dmg(app: Path, dmg: Path):
    dmg.unlink(missing_ok=True)
    # A folder on the same volume lets APFS clone the app instead of copying it.
    with tempfile.TemporaryDirectory(dir=app.parent, prefix=".dmg_") as tmp:
        root = Path(tmp) / APP_NAME  # becomes the root folder of the volume, which also takes its name
        root.mkdir()
        os.chmod(root, 0o755)
        run(["/bin/cp", "-Rc", app, root])
        os.symlink("/Applications", root / "Applications")
        _diskutil("image", "create", "from", "--format", "ULMO", root, dmg, timeout=300)


def _read_macho(data: bytes) -> tuple[bool, str, list[str]]:
    """Return whether a Mach-O file is arm64, its minimum macOS version and the libraries it links."""
    magic, cpu, _, _, ncmds = struct.unpack_from("<IIIII", data, 0)
    if magic != 0xFEEDFACF:
        raise RuntimeError(f"The launcher is not a thin 64-bit Mach-O file (magic 0x{magic:08x})")
    minos, libs, off = "", [], 32
    for _ in range(ncmds):
        cmd, size = struct.unpack_from("<II", data, off)
        if cmd == 0x32:  # LC_BUILD_VERSION
            raw = struct.unpack_from("<I", data, off + 12)[0]
            minos = f"{raw >> 16}.{(raw >> 8) & 0xFF}"
        elif cmd & 0x7FFFFFFF in (0x0C, 0x18, 0x1F):  # LC_LOAD_DYLIB, LC_LOAD_WEAK_DYLIB, LC_REEXPORT_DYLIB
            name_at = off + struct.unpack_from("<I", data, off + 8)[0]
            libs.append(data[name_at : off + size].split(b"\0", 1)[0].decode())
        off += size
    return cpu == 0x0100000C, minos, libs


def _check(ok: bool, problem: str):
    if not ok:
        raise RuntimeError(f"DMG check failed: {problem}")


def _check_app(app: Path, base_zip: Path, version: str) -> int:
    verify = ["/usr/bin/codesign", "--verify", "--deep", "--strict", str(app)]
    res = subprocess.run(verify, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=300, check=False)
    _check(res.returncode == 0, f"invalid signature: {res.stderr.strip()}")

    plist_raw = (app / "Contents" / "Info.plist").read_bytes()
    _check(plistlib.loads(plist_raw) == info_plist(version), "unexpected Info.plist")
    _check((app / "Contents" / "Resources" / "AppIcon.icns").is_file(), "no icon")

    launcher = (app / "Contents" / "MacOS" / EXECUTABLE).read_bytes()
    is_arm64, minos, libs = _read_macho(launcher)
    _check(is_arm64 and minos == MIN_MACOS, f"launcher built for arm64={is_arm64}, macOS {minos}")
    foreign = [lib for lib in libs if not lib.startswith(("/System/Library/", "/usr/lib/"))]
    _check(not foreign, f"launcher needs libraries a player does not have: {foreign}")
    for label, data in (("launcher", launcher), ("Info.plist", plist_raw)):
        for private in {str(REPO), str(Path.home())}:
            _check(private.encode() not in data, f"{label} contains the local path {private}")

    game = app / "Contents" / "Resources" / "game"
    actual = {p.relative_to(game).as_posix(): p for p in game.rglob("*") if not p.is_dir()}
    with zipfile.ZipFile(base_zip) as zf:
        expected = {rel: info.CRC for rel, info in release_base.list_files(zf).items() if rel != WINDOWS_LAUNCHER}
    _check(set(actual) == set(expected), f"game files differ: {sorted(set(actual) ^ set(expected))}")
    for rel, path in actual.items():
        if rel != release_base.CORE_DATA_ENTRY:
            _check(zlib.crc32(path.read_bytes()) == expected[rel], f"modified game file {rel}")
    with zipfile.ZipFile(actual[release_base.CORE_DATA_ENTRY]) as core, release_base.open_core_data(base_zip) as base:
        _check(core.testzip() is None, "damaged core_data.zip")
        _check(core.namelist() == base.namelist(), "core_data.zip has other entries than the base release")
        changes = release_base.core_data_changes(base)
        for info in base.infolist():
            crc = zlib.crc32(changes[info.filename]) if info.filename in changes else info.CRC
            _check(core.getinfo(info.filename).CRC == crc, f"outdated {info.filename} in core_data.zip")
    return len(actual)


def check_dmg(dmg: Path, base_zip: Path, version: str):
    """Mount the finished DMG and compare its content with the sources."""
    with tempfile.TemporaryDirectory() as mnt:
        _diskutil("image", "attach", "--readOnly", "--nobrowse", "--mountPoint", mnt, dmg, timeout=120)
        try:
            info = ["/usr/sbin/diskutil", "info", "-plist", mnt]
            res = subprocess.run(info, stdin=subprocess.DEVNULL, capture_output=True, timeout=60, check=True)
            volume = plistlib.loads(res.stdout)["VolumeName"]
            _check(volume == APP_NAME, f"unexpected volume name {volume!r}")
            root = Path(mnt)
            names = {p.name for p in root.iterdir() if not p.name.startswith(".")}
            _check(names == {f"{APP_NAME}.app", "Applications"}, f"unexpected content {sorted(names)}")
            count = _check_app(root / f"{APP_NAME}.app", base_zip, version)
        finally:
            _diskutil("eject", mnt, timeout=120)
    print(f"[mac] Checked {dmg.name}: signature, launcher, core data and {count} game files are correct", flush=True)


def main():
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--app-only", action="store_true", help="stop after the .app, without building the DMG")
    ap.add_argument("--sign-identity", metavar="NAME", help="Developer ID Application identity (default: ad-hoc signature)")
    ap.add_argument("--notary-profile", metavar="NAME", help="send the DMG to Apple with this notarytool keychain profile")
    args = ap.parse_args()
    if sys.platform != "darwin":
        ap.error("the macOS app can only be built on a Mac")
    if args.notary_profile and (args.app_only or not args.sign_identity):
        ap.error("--notary-profile needs --sign-identity and a DMG")

    version = source_version()
    warn_about_base_only_changes()
    base_zip = release_base.fetch_windows_zip()
    app = REPO / "out" / f"macos_v{version}" / f"{APP_NAME}.app"
    build_app(app, base_zip, version)
    sign(app, args.sign_identity)
    print(f"[mac] App ready: {app}", flush=True)
    if args.app_only:
        return

    dmg = REPO / "out" / DMG_NAME
    build_dmg(app, dmg)
    if args.sign_identity:
        sign(dmg, args.sign_identity)
    if args.notary_profile:
        run(["/usr/bin/xcrun", "notarytool", "submit", dmg, "--keychain-profile", args.notary_profile, "--wait"], timeout=7200)
        run(["/usr/bin/xcrun", "stapler", "staple", dmg], timeout=300)
    check_dmg(dmg, base_zip, version)
    print(f"[mac] DMG ready: {dmg} ({dmg.stat().st_size:,} B)", flush=True)


if __name__ == "__main__":
    main()
