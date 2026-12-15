"""In-process counters, gauges and histograms for Python services."""
from __future__ import annotations

import threading
from collections.abc import Iterable
from typing import Any


def _label_key(labels: dict[str, str] | None) -> tuple[tuple[str, str], ...]:
    if not labels:
        return ()
    return tuple(sorted((str(k), str(v)) for k, v in labels.items()))


def _format_bound(bound: float) -> str:
    if bound == int(bound):
        return str(int(bound))
    return str(bound)


def _format_labels(labels: tuple[tuple[str, str], ...]) -> str:
    if not labels:
        return ""
    inner = ",".join(f'{key}="{value}"' for key, value in labels)
    return "{" + inner + "}"


class MetricsRegistry:
    """Thread-safe metrics registry with Prometheus text rendering."""

    def __init__(self, service: str) -> None:
        self.service = service
        self._lock = threading.Lock()
        self._counters: dict[tuple[str, tuple[tuple[str, str], ...]], int | float] = {}
        self._gauges: dict[tuple[str, tuple[tuple[str, str], ...]], float] = {}
        self._histograms: dict[tuple[str, tuple[tuple[str, str], ...]], dict[str, Any]] = {}
        self._created = threading.Event()

    # -- recording ---------------------------------------------------------

    def increment(self, name: str, value: int | float = 1, labels: dict[str, str] | None = None) -> None:
        key = (name, _label_key(labels))
        with self._lock:
            self._counters[key] = self._counters.get(key, 0) + value

    def set_gauge(self, name: str, value: float, labels: dict[str, str] | None = None) -> None:
        key = (name, _label_key(labels))
        with self._lock:
            self._gauges[key] = float(value)

    def observe(
        self,
        name: str,
        value: float,
        labels: dict[str, str] | None = None,
        buckets: Iterable[float] = (5, 10, 25, 50, 100, 250, 500, 1000),
    ) -> None:
        key = (name, _label_key(labels))
        bucket_list = tuple(sorted(float(b) for b in buckets))
        with self._lock:
            entry = self._histograms.get(key)
            if entry is None:
                entry = {
                    "buckets": bucket_list,
                    "counts": [0] * (len(bucket_list) + 1),
                    "count": 0,
                    "sum": 0.0,
                    "max": 0.0,
                }
                self._histograms[key] = entry
            entry["count"] += 1
            entry["sum"] += float(value)
            if value > entry["max"]:
                entry["max"] = float(value)
            placed = len(bucket_list)
            for index, bound in enumerate(bucket_list):
                if value <= bound:
                    placed = index
                    break
            entry["counts"][placed] += 1

    # -- reads -------------------------------------------------------------

    def counter_value(self, name: str, labels: dict[str, str] | None = None) -> int | float:
        with self._lock:
            return self._counters.get((name, _label_key(labels)), 0)

    def gauge_value(self, name: str, labels: dict[str, str] | None = None) -> float | None:
        with self._lock:
            return self._gauges.get((name, _label_key(labels)))

    def snapshot(self) -> dict[str, Any]:
        with self._lock:
            counters = [
                {"name": name, "labels": dict(labels), "value": value}
                for (name, labels), value in sorted(self._counters.items())
            ]
            gauges = [
                {"name": name, "labels": dict(labels), "value": value}
                for (name, labels), value in sorted(self._gauges.items())
            ]
            histograms = []
            for (name, labels), entry in sorted(self._histograms.items()):
                cumulative: dict[str, int] = {}
                running = 0
                for index, bound in enumerate(entry["buckets"]):
                    running += entry["counts"][index]
                    cumulative[_format_bound(bound)] = running
                running += entry["counts"][-1]
                cumulative["+Inf"] = running
                mean = entry["sum"] / entry["count"] if entry["count"] else 0.0
                histograms.append({
                    "name": name,
                    "labels": dict(labels),
                    "count": entry["count"],
                    "sum": entry["sum"],
                    "max": entry["max"],
                    "mean": mean,
                    "buckets": cumulative,
                })
            return {
                "service": self.service,
                "counters": counters,
                "gauges": gauges,
                "histograms": histograms,
            }

    def render_prometheus(self) -> str:
        """Render metrics in Prometheus text exposition format."""
        lines: list[str] = [f"# service {self.service}"]
        with self._lock:
            for (name, labels), value in sorted(self._counters.items()):
                lines.append(f"{name}_total{_format_labels(labels)} {value}")
            for (name, labels), value in sorted(self._gauges.items()):
                lines.append(f"{name}{_format_labels(labels)} {value}")
            for (name, labels), entry in sorted(self._histograms.items()):
                running = 0
                for index, bound in enumerate(entry["buckets"]):
                    running += entry["counts"][index]
                    combined = labels + (("le", _format_bound(bound)),)
                    lines.append(f"{name}_bucket{_format_labels(combined)} {running}")
                running += entry["counts"][-1]
                combined = labels + (("le", "+Inf"),)
                lines.append(f"{name}_bucket{_format_labels(combined)} {running}")
                lines.append(f"{name}_count{_format_labels(labels)} {entry['count']}")
                lines.append(f"{name}_sum{_format_labels(labels)} {entry['sum']}")
        return "\n".join(lines) + "\n"


_DEFAULT_REGISTRY_LOCK = threading.Lock()
_DEFAULT_REGISTRY: MetricsRegistry | None = None


def default_registry(service: str = "platform-bench") -> MetricsRegistry:
    global _DEFAULT_REGISTRY
    with _DEFAULT_REGISTRY_LOCK:
        if _DEFAULT_REGISTRY is None:
            _DEFAULT_REGISTRY = MetricsRegistry(service)
        return _DEFAULT_REGISTRY


def reset_default_registry() -> None:
    global _DEFAULT_REGISTRY
    with _DEFAULT_REGISTRY_LOCK:
        _DEFAULT_REGISTRY = None
