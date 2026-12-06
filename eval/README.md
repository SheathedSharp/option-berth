# oberth-eval

Stdlib-only agent scenario harness for option-berth. Contract and metrics:
[docs/agent/agent-eval.md](../docs/agent/agent-eval.md).

```bash
python3 eval/run.py --list
PYTHONPATH=eval python3 -m oberth_eval --dry-run --suite platform
PYTHONPATH=eval python3 -m oberth_eval.gateway --help
PYTHONPATH=eval python3 -m oberth_eval.export_site --help
```
