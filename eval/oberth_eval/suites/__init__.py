"""Registered scenario suites."""

from __future__ import annotations

from oberth_eval.models import Scenario
from oberth_eval.suites.smoke import SMOKE_SCENARIOS
from oberth_eval.suites.wild import WILD_SCENARIOS
from oberth_eval.suites.wild import SUITE as WILD_SUITE

SUITES = (WILD_SUITE,)
SCENARIOS: dict[str, Scenario] = {**WILD_SCENARIOS}
ALL_KNOWN_SCENARIOS: dict[str, Scenario] = {**SCENARIOS, **SMOKE_SCENARIOS}
SMOKE_SCENARIO = "missing-artifact"

__all__ = [
    "SUITES",
    "SCENARIOS",
    "WILD_SUITE",
    "WILD_SCENARIOS",
    "SMOKE_SCENARIOS",
    "ALL_KNOWN_SCENARIOS",
    "SMOKE_SCENARIO",
]
