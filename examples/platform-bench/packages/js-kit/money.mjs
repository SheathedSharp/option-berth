// Integer minor-unit money helpers shared by Node services.

export function applyBpsFloor(amountCents, bps) {
  return Math.trunc((amountCents * bps) / 10000);
}

export function applyBpsRoundHalfUp(amountCents, bps) {
  const product = amountCents * bps;
  const negative = product < 0;
  const magnitude = Math.abs(product);
  const rounded = Math.floor((magnitude + 5000) / 10000);
  return negative ? -rounded : rounded;
}

export function formatCents(amountCents) {
  const negative = amountCents < 0;
  const magnitude = Math.abs(amountCents);
  const whole = Math.floor(magnitude / 100);
  const fraction = String(magnitude % 100).padStart(2, "0");
  return `${negative ? "-" : ""}${whole}.${fraction}`;
}

export function parseCents(raw) {
  const text = String(raw ?? "").trim();
  if (!text) throw new Error("empty amount");
  const match = /^(-?)(\d+)(?:\.(\d{1,2}))?$/.exec(text);
  if (!match) throw new Error(`invalid amount ${JSON.stringify(raw)}`);
  const sign = match[1] === "-" ? -1 : 1;
  const whole = Number.parseInt(match[2], 10);
  const fraction = Number.parseInt((match[3] ?? "").padEnd(2, "0"), 10);
  return sign * (whole * 100 + fraction);
}

export function addMoney(a, b) {
  if (a.currency !== b.currency) {
    throw new Error(`currency mismatch: ${a.currency} + ${b.currency}`);
  }
  return { currency: a.currency, amountCents: a.amountCents + b.amountCents };
}

export function sumMoney(values) {
  if (!values.length) return { currency: "USD", amountCents: 0 };
  return values.slice(1).reduce((total, value) => addMoney(total, value), { ...values[0] });
}

export function allocateCents(totalCents, weights) {
  if (!weights.length) return [];
  const clean = weights.map((weight) => Math.max(0, Math.trunc(weight)));
  const totalWeight = clean.reduce((sum, weight) => sum + weight, 0);
  const parts = new Array(weights.length).fill(0);
  if (totalWeight === 0) return parts;
  const remainders = [];
  let distributed = 0;
  clean.forEach((weight, index) => {
    const numerator = totalCents * weight;
    const base = Math.trunc(numerator / totalWeight);
    const remainder = Math.abs(numerator % totalWeight);
    parts[index] = base;
    distributed += base;
    if (weight > 0) remainders.push({ index, remainder });
  });
  let leftover = totalCents - distributed;
  const step = leftover < 0 ? -1 : 1;
  leftover = Math.abs(leftover);
  remainders.sort((a, b) => (b.remainder - a.remainder) || (a.index - b.index));
  for (let i = 0; i < leftover && remainders.length > 0; i += 1) {
    parts[remainders[i % remainders.length].index] += step;
  }
  return parts;
}

export function convertCurrency(amountCents, rate) {
  if (!Number.isFinite(rate) || rate <= 0) {
    throw new Error(`invalid fx rate ${rate}`);
  }
  const scaled = amountCents * rate;
  return scaled >= 0 ? Math.floor(scaled + 0.5) : -Math.floor(-scaled + 0.5);
}

export function taxFor(taxableCents, rateBps) {
  if (taxableCents <= 0 || rateBps <= 0) return 0;
  return applyBpsFloor(taxableCents, rateBps);
}

export function formatMoney(amountCents, currency = "USD") {
  return `${currency.toUpperCase()} ${formatCents(amountCents)}`;
}

export function clampNonNegative(amountCents) {
  return Math.max(0, Math.trunc(amountCents));
}
