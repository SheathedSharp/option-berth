"""Test-only aggregate of split harness modules (legacy ``agent_eval_lib`` shape)."""

from oberth_eval import agents, boundary, env, git_diff, isolation, models, net, reporting, shims, traces

_NAMESPACES = (
    agents,
    boundary,
    env,
    git_diff,
    isolation,
    models,
    net,
    reporting,
    shims,
    traces,
)

for _namespace in _NAMESPACES:
    for _name in dir(_namespace):
        if _name.startswith("__"):
            continue
        globals()[_name] = getattr(_namespace, _name)
