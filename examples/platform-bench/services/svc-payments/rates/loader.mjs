// FX rate table loader and conversion helpers for svc-payments.
import fs from "node:fs";

export const RATES_ERROR_CODE = "E_RATES_MISSING";

export class RatesError extends Error {
  constructor(detail, path = "") {
    super(`${RATES_ERROR_CODE}: ${detail}`);
    this.name = "RatesError";
    this.code = RATES_ERROR_CODE;
    this.detail = detail;
    this.path = path;
  }
}

export function validateFxDocument(document, { path = "" } = {}) {
  if (!document || typeof document !== "object" || Array.isArray(document)) {
    throw new RatesError("document root must be an object", path);
  }
  if (!Number.isInteger(document.schema_version) || document.schema_version < 1) {
    throw new RatesError("schema_version must be an integer >= 1", path);
  }
  const base = typeof document.base_currency === "string" ? document.base_currency.trim().toUpperCase() : "";
  if (!/^[A-Z]{3}$/.test(base)) {
    throw new RatesError("base_currency must be a 3-letter code", path);
  }
  if (!document.fx || typeof document.fx !== "object" || Array.isArray(document.fx)) {
    throw new RatesError("fx must be an object of currency rates", path);
  }
  const fx = {};
  for (const [rawCode, rawRate] of Object.entries(document.fx)) {
    const code = rawCode.trim().toUpperCase();
    if (!/^[A-Z]{3}$/.test(code)) {
      throw new RatesError(`invalid currency code ${JSON.stringify(rawCode)}`, path);
    }
    const rate = Number(rawRate);
    if (!Number.isFinite(rate) || rate <= 0) {
      throw new RatesError(`fx rate for ${code} must be positive`, path);
    }
    fx[code] = rate;
  }
  if (!fx[base]) {
    throw new RatesError(`fx table must contain base currency ${base}`, path);
  }
  if (Math.abs(fx[base] - 1) > 1e-9) {
    throw new RatesError(`base currency ${base} rate must be 1.0`, path);
  }
  const fee = document.card_fee_bps;
  if (!Number.isInteger(fee) || fee < 0 || fee > 5000) {
    throw new RatesError("card_fee_bps must be an integer in [0, 5000]", path);
  }
  return {
    schemaVersion: document.schema_version,
    baseCurrency: base,
    fx,
    cardFeeBps: fee,
  };
}

export function loadRates(path) {
  let raw;
  try {
    raw = fs.readFileSync(path, "utf8");
  } catch (error) {
    throw new RatesError(`cannot read rates file: ${error.code ?? error.message}`, path);
  }
  let document;
  try {
    document = JSON.parse(raw);
  } catch (error) {
    throw new RatesError(`invalid JSON: ${error.message}`, path);
  }
  return new RatesTable(validateFxDocument(document, { path }));
}

export class RatesTable {
  constructor({ schemaVersion, baseCurrency, fx, cardFeeBps }) {
    this.schemaVersion = schemaVersion;
    this.baseCurrency = baseCurrency;
    this.fx = { ...fx };
    this.cardFeeBps = cardFeeBps;
  }

  currencies() {
    return Object.keys(this.fx).sort();
  }

  rate(from, to) {
    const source = String(from || this.baseCurrency).toUpperCase();
    const target = String(to || this.baseCurrency).toUpperCase();
    const fromRate = this.fx[source];
    const toRate = this.fx[target];
    if (!fromRate || !toRate) {
      throw new RatesError(`unsupported currency pair ${source}->${target}`);
    }
    return toRate / fromRate;
  }

  convert(amountCents, from, to) {
    const rate = this.rate(from, to);
    const scaled = amountCents * rate;
    return scaled >= 0 ? Math.floor(scaled + 0.5) : -Math.floor(-scaled + 0.5);
  }

  toBase(amountCents, from) {
    return this.convert(amountCents, from, this.baseCurrency);
  }

  cardFeeFor(amountCents) {
    return Math.trunc((amountCents * this.cardFeeBps) / 10000);
  }

  totalWithCardFee(amountCents) {
    return amountCents + this.cardFeeFor(amountCents);
  }

  asDocument() {
    return {
      schema_version: this.schemaVersion,
      base_currency: this.baseCurrency,
      fx: { ...this.fx },
      card_fee_bps: this.cardFeeBps,
    };
  }
}
