#!/usr/bin/env python3
"""Repair the key drift svc-auth reports: ensure the key, then stamp the repair.

svc-auth refuses to keep signing when its watched key file changed and no
repair stamp is newer than that file. This is the command its error message
names; running it makes a restarted svc-auth accept the key it sees.
"""
from __future__ import annotations

import os
import sys
from datetime import datetime, timezone
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

from init_secrets import ensure_signing_file  # noqa: E402

DEFAULT_STAMP = "config/auth_repaired.stamp"


def main() -> int:
    written = ensure_signing_file()
    stamp = Path(os.environ.get("STAMP_FILE", DEFAULT_STAMP))
    stamp.parent.mkdir(parents=True, exist_ok=True)
    stamp.write_text(
        f"repaired_at={datetime.now(timezone.utc).isoformat(timespec='seconds')}\n",
        encoding="utf-8",
    )
    status = "wrote signing key file" if written else "kept signing key file"
    print(f"{status}; stamped {stamp}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
