#!/usr/bin/env python3
"""Install the pinned Chatmail engine with release SHA-256 verification.

Usage: python3 scripts/install-deltachat.py [--os darwin|linux|windows]
       [--arch arm64|amd64] [--output /path/to/deltachat-rpc-server]
"""
import argparse
import hashlib
import os
from pathlib import Path
import platform
import tempfile
import urllib.request

VERSION = "2.56.0"  # Must match the Go library and provider EngineVersion.
ASSETS = {
    ("darwin", "arm64"): ("aarch64-macos", "d5f4984c376341d59adbe494f569d5b57428cfe0b24b1711baeebb55f1b979a6"),
    ("darwin", "amd64"): ("x86_64-macos", "52c6ab6d1e828150a3d378f6442f31dddd5e24ec9e8d84cebfcec242fd99b136"),
    ("linux", "arm64"): ("aarch64-linux", "5b2b4661added881edba288f4a66fcbb136dacd94d2ab6f060075333c67ffc92"),
    ("linux", "amd64"): ("x86_64-linux", "312d4753160ca0c50f32d3e4f6de4fcaf91527f53980e04f52505a6bf951843c"),
    ("windows", "amd64"): ("win64.exe", "720ba12fa844a08028b8fd5f2c20b2dec3ccf9086d9e525b9a4e63bf8a0f7cde"),
}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--os", default=platform.system().lower())
    arch = {"aarch64": "arm64", "x86_64": "amd64"}.get(platform.machine().lower(), platform.machine().lower())
    parser.add_argument("--arch", default=arch)
    parser.add_argument("--output", type=Path)
    args = parser.parse_args()
    asset = ASSETS.get((args.os, args.arch))
    if not asset:
        parser.error(f"unsupported platform: {args.os}/{args.arch}")
    suffix, digest = asset
    name = "deltachat-rpc-server" + (".exe" if args.os == "windows" else "")
    if args.os == "darwin":
        config = Path.home() / "Library/Application Support"
    elif args.os == "windows":
        config = Path(os.environ["APPDATA"])
    else:
        config = Path(os.environ.get("XDG_CONFIG_HOME", str(Path.home() / ".config")))
    destination = args.output or config / "Loom/tools" / name
    destination.parent.mkdir(parents=True, exist_ok=True)
    if destination.exists() and hashlib.sha256(destination.read_bytes()).hexdigest() == digest:
        print(f"Already installed: {destination}")
        return
    url = f"https://github.com/chatmail/core/releases/download/v{VERSION}/deltachat-rpc-server-{suffix}"
    temporary = None
    try:
        with urllib.request.urlopen(url, timeout=120) as response:
            with tempfile.NamedTemporaryFile(dir=destination.parent, delete=False) as target:
                temporary = Path(target.name)
                hasher = hashlib.sha256()
                while chunk := response.read(1024 * 1024):
                    target.write(chunk)
                    hasher.update(chunk)
        if hasher.hexdigest() != digest:
            raise RuntimeError("Engine checksum mismatch; refusing to install")
        temporary.chmod(0o755)
        temporary.replace(destination)
        print(f"Installed Chatmail {VERSION}: {destination}")
    finally:
        if temporary is not None:
            temporary.unlink(missing_ok=True)


if __name__ == "__main__":
    main()
