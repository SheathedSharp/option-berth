---
name: option-berth
description: Zero-config worktree berth microkernel (berth_sense, berth_apply, berth_verify) for isolated Compose/native services, port remapping, CoW state, and cross-worktree safety.
metadata:
  version: "5.0.0"
  source: "github.com/SheathedSharp/option-berth"
---

# option-berth v5

3 MCP primitives (CLI: `oberth sense|up|fork|restart|checkpoint|reset|down|verify|logs|worktrees`):

1. **`berth_sense`** (`all=true` lists worktrees; `since_revision` skips unchanged):
   - Zero-config topology (Compose, `package.json`, `Procfile`, `go.mod`, optional `oberth.yaml`).
   - Returns `nodes` (with inlined `first_error`), `port_conflicts`, `state_units`, and `coverage`.
   - If `coverage != "observable"`, empty ports are unknown; check `oberth doctor --only listener_observation`.
2. **`berth_apply`** (`action`: `up|fork|restart|checkpoint|reset|down`):
   - `up`/`fork`: isolates Compose outside the repo, auto-remaps colliding ports, shields tracked SQLite via CoW, serves `http://<svc>.<slug>.localhost:17000`.
   - Selective borrow: `only=["web"], borrow_deps=true` reuses parent's live API/DB.
   - Detached native server: `action="up", name="app", cmd="...", port=3000`.
   - Never create `oberth.yaml` just to wrap Compose, never edit tracked files for ports, never kill external/sibling PIDs or containers.
3. **`berth_verify`**: HTTP/TCP probes, node error scan, `check_git_clean=true`, `check_siblings=true`.

Skip `oberth` on pure offline code/test tasks.
