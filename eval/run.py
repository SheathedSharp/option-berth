#!/usr/bin/env python3
import sys
from pathlib import Path

_eval_root = Path(__file__).resolve().parent
if str(_eval_root) not in sys.path:
    sys.path.insert(0, str(_eval_root))

from oberth_eval.cli import main

if __name__ == "__main__":
    raise SystemExit(main())
