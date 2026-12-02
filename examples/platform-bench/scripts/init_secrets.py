#!/usr/bin/env python3
"""Create the signing key svc-auth signs session tokens with.

Never overwrites an existing key unless `--force` is given: replacing a key
invalidates every session signed with the old one, which is a deliberate act,
not a side effect of running setup again.
"""
from __future__ import annotations

import argparse
import os
import secrets
from pathlib import Path

DEFAULT_PATH = "config/jwt_secret.key"
FILE_MODE = 0o600


def target_file_path() -> Path:
    return Path(os.environ.get("SECRET_FILE", DEFAULT_PATH))


def ensure_signing_file(force: bool = False) -> bool:
    """Return True if a fresh key file was written, False if kept."""
    path = target_file_path()
    if path.exists() and not force:
        return False
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(secrets.token_hex(32) + "\n", encoding="utf-8")
    try:
        os.chmod(path, FILE_MODE)
    except OSError:
        pass
    return True


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--force", action="store_true", help="replace an existing key")
    args = parser.parse_args(argv)
    written = ensure_signing_file(args.force)
    print("wrote signing key file" if written else "kept signing key file")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
