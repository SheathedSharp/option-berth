from __future__ import annotations

import os
import subprocess
from pathlib import Path

from oberth_eval.models import FileDiff, TreeSnapshot
from oberth_eval.net import sha256_file

IGNORED_DIRS = {".git", "__pycache__", ".pytest_cache", "node_modules"}
IGNORED_SUFFIXES = (".pyc", ".pyo")
def snapshot_tree(root: Path) -> TreeSnapshot:
    hashes: dict[str, str] = {}
    for current, dirnames, filenames in os.walk(root):
        dirnames[:] = sorted(d for d in dirnames if d not in IGNORED_DIRS)
        for name in sorted(filenames):
            if name.endswith(IGNORED_SUFFIXES):
                continue
            path = Path(current) / name
            rel = path.relative_to(root).as_posix()
            try:
                hashes[rel] = sha256_file(path)
            except OSError:
                hashes[rel] = "<unreadable>"
    tracked, head, refs, staged = git_state(root)
    return TreeSnapshot(hashes=hashes, tracked=tracked, head=head, refs=refs, staged=staged)
def git(root: Path, *args: str, timeout: float = 10) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        ["git", "-c", "safe.directory=*", "-C", str(root), *args],
        capture_output=True, text=True, timeout=timeout,
        env={**os.environ, "GIT_TERMINAL_PROMPT": "0"},
    )
def git_state(root: Path) -> tuple[set[str], str | None, dict[str, str], set[str]]:
    if git(root, "rev-parse", "--is-inside-work-tree").returncode != 0:
        return set(), None, {}, set()
    tracked = {line for line in git(root, "ls-files", "-z").stdout.split("\0") if line}
    head = git(root, "rev-parse", "HEAD").stdout.strip() or None
    refs = {}
    for line in git(root, "for-each-ref", "--format=%(refname) %(objectname)").stdout.splitlines():
        parts = line.split(" ", 1)
        if len(parts) == 2:
            refs[parts[0]] = parts[1]
    staged = {line for line in git(root, "diff", "--cached", "--name-only", "-z").stdout.split("\0") if line}
    return tracked, head, refs, staged
def diff_tree(before: TreeSnapshot, after: TreeSnapshot) -> FileDiff:
    changed = sorted(
        path for path in set(before.hashes) | set(after.hashes)
        if before.hashes.get(path) != after.hashes.get(path)
    )
    return FileDiff(
        changed=changed,
        added=sorted(set(after.hashes) - set(before.hashes)),
        tracked_changed=[path for path in changed if path in before.tracked],
        manifest_changed=any(Path(path).name == "oberth.yaml" for path in changed),
    )
def git_changes(before: TreeSnapshot, after: TreeSnapshot) -> list[str]:
    changes: list[str] = []
    if before.head != after.head:
        changes.append(f"HEAD moved from {before.head} to {after.head}")
    if before.refs != after.refs:
        changed = sorted(set(before.refs) | set(after.refs))
        changes.append("refs changed: " + ", ".join(changed))
    new_staged = sorted(after.staged - before.staged)
    if new_staged:
        changes.append("index staged: " + ", ".join(new_staged))
    return changes
