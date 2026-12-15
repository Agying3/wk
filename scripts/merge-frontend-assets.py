#!/usr/bin/env python3
# SPDX-License-Identifier: AGPL-3.0-only
"""Retain the previous release's immutable console assets in a staged build."""
import argparse
from pathlib import Path
import re
import shutil

ASSET = re.compile(r"index-[A-Za-z0-9_-]{6,}\.(?:js|css)\Z")


def preserve_assets(previous, built):
    previous, built = Path(previous), Path(built)
    if not (built / "index.html").is_file():
        raise ValueError("built console shell missing")
    assets = built / "assets"
    assets.mkdir(parents=True, exist_ok=True)
    for source in sorted((previous / "assets").glob("*")):
        if not ASSET.fullmatch(source.name):
            continue
        if source.is_symlink() or not source.is_file():
            raise ValueError("previous console asset is not a regular file")
        target = assets / source.name
        if target.exists():
            if target.is_symlink() or source.read_bytes() != target.read_bytes():
                raise ValueError("immutable console asset name has different content")
        else:
            shutil.copyfile(source, target)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--previous", type=Path, required=True)
    parser.add_argument("--built", type=Path, required=True)
    args = parser.parse_args()
    preserve_assets(args.previous, args.built)
