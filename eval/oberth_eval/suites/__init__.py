"""Registered scenario suites."""

from __future__ import annotations

from oberth_eval.models import Scenario
from oberth_eval.suites.cold import SCENARIOS as COLD_SCENARIOS
from oberth_eval.suites.cold import SUITE as COLD_SUITE
from oberth_eval.suites.platform import PLATFORM_SCENARIOS
from oberth_eval.suites.platform import SUITE as PLATFORM_SUITE
from oberth_eval.suites.smoke import SMOKE_SCENARIOS

SUITES = (PLATFORM_SUITE, COLD_SUITE)
SCENARIOS: dict[str, Scenario] = {**PLATFORM_SCENARIOS, **COLD_SCENARIOS}
ALL_KNOWN_SCENARIOS: dict[str, Scenario] = {**SCENARIOS, **SMOKE_SCENARIOS}
SMOKE_SCENARIO = "missing-artifact"

__all__ = [
    "SUITES",
    "SCENARIOS",
    "SMOKE_SCENARIOS",
    "ALL_KNOWN_SCENARIOS",
    "SMOKE_SCENARIO",
]
