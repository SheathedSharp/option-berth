#!/usr/bin/env python3
"""Run contract codegen then compile one Go service binary under services/bin/."""
from __future__ import annotations

import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
SERVICES_DIR = ROOT / "services"


def main(argv: list[str]) -> int:
    if len(argv) != 1 or not argv[0].startswith(("svc-", "bff-", "edge-")):
        print("usage: python3 scripts/build_go_service.py <service-name>", file=sys.stderr)
        return 2
    name = argv[0]
    subprocess.run([sys.executable, str(ROOT / "scripts" / "codegen.py")], cwd=str(ROOT), check=True)
    subprocess.run(
        ["go", "build", "-o", f"bin/{name}", f"./{name}"],
        cwd=str(SERVICES_DIR),
        check=True,
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
