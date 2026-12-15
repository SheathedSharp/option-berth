// In-process counters, gauges and histograms for Node services.

function labelKey(labels) {
  if (!labels) return "";
  return Object.keys(labels)
    .sort()
    .map((key) => `${key}=${labels[key]}`)
    .join(",");
}

function formatLabels(key) {
  if (!key) return "";
  const inner = key
    .split(",")
    .filter(Boolean)
    .map((pair) => {
      const index = pair.indexOf("=");
      return `${pair.slice(0, index)}="${pair.slice(index + 1)}"`;
    })
    .join(",");
  return `{${inner}}`;
}

export class MetricsRegistry {
  constructor(service) {
    this.service = service;
    this.counters = new Map();
    this.gauges = new Map();
    this.histograms = new Map();
  }

  increment(name, value = 1, labels = undefined) {
    const key = `${name}|${labelKey(labels)}`;
    const entry = this.counters.get(key) ?? { name, labels: labels ?? {}, value: 0 };
    entry.value += value;
    this.counters.set(key, entry);
  }

  setGauge(name, value, labels = undefined) {
    const key = `${name}|${labelKey(labels)}`;
    this.gauges.set(key, { name, labels: labels ?? {}, value: Number(value) });
  }

  observe(name, value, labels = undefined, buckets = [5, 10, 25, 50, 100, 250, 500, 1000]) {
    const key = `${name}|${labelKey(labels)}`;
    let entry = this.histograms.get(key);
    if (!entry) {
      const sorted = [...buckets].map(Number).sort((a, b) => a - b);
      entry = {
        name,
        labels: labels ?? {},
        buckets: sorted,
        counts: new Array(sorted.length + 1).fill(0),
        count: 0,
        sum: 0,
        max: 0,
      };
      this.histograms.set(key, entry);
    }
    entry.count += 1;
    entry.sum += Number(value);
    if (value > entry.max) entry.max = Number(value);
    let placed = entry.buckets.length;
    for (let index = 0; index < entry.buckets.length; index += 1) {
      if (value <= entry.buckets[index]) {
        placed = index;
        break;
      }
    }
    entry.counts[placed] += 1;
  }

  counterValue(name, labels = undefined) {
    return this.counters.get(`${name}|${labelKey(labels)}`)?.value ?? 0;
  }

  gaugeValue(name, labels = undefined) {
    return this.gauges.get(`${name}|${labelKey(labels)}`)?.value ?? null;
  }

  snapshot() {
    const counters = [...this.counters.values()]
      .map((entry) => ({ ...entry }))
      .sort((a, b) => a.name.localeCompare(b.name));
    const gauges = [...this.gauges.values()]
      .map((entry) => ({ ...entry }))
      .sort((a, b) => a.name.localeCompare(b.name));
    const histograms = [...this.histograms.values()]
      .map((entry) => {
        const cumulative = {};
        let running = 0;
        entry.buckets.forEach((bound, index) => {
          running += entry.counts[index];
          cumulative[String(bound)] = running;
        });
        running += entry.counts[entry.counts.length - 1];
        cumulative["+Inf"] = running;
        return {
          name: entry.name,
          labels: entry.labels,
          count: entry.count,
          sum: entry.sum,
          max: entry.max,
          mean: entry.count ? entry.sum / entry.count : 0,
          buckets: cumulative,
        };
      })
      .sort((a, b) => a.name.localeCompare(b.name));
    return { service: this.service, counters, gauges, histograms };
  }

  renderPrometheus() {
    const lines = [`# service ${this.service}`];
    for (const entry of this.snapshot().counters) {
      lines.push(`${entry.name}_total${formatLabels(labelKey(entry.labels))} ${entry.value}`);
    }
    for (const entry of this.snapshot().gauges) {
      lines.push(`${entry.name}${formatLabels(labelKey(entry.labels))} ${entry.value}`);
    }
    for (const entry of this.snapshot().histograms) {
      for (const [bound, count] of Object.entries(entry.buckets)) {
        const labels = { ...entry.labels, le: bound };
        lines.push(`${entry.name}_bucket${formatLabels(labelKey(labels))} ${count}`);
      }
      lines.push(`${entry.name}_count${formatLabels(labelKey(entry.labels))} ${entry.count}`);
      lines.push(`${entry.name}_sum${formatLabels(labelKey(entry.labels))} ${entry.sum}`);
    }
    return `${lines.join("\n")}\n`;
  }
}

export function createMetrics(service) {
  return new MetricsRegistry(service);
}
