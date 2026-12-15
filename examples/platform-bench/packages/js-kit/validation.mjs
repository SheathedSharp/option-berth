// Schema and field validators for Node services.

export const SKU_PATTERN = /^[a-z0-9][a-z0-9-]{1,62}$/;
export const REGION_PATTERN = /^[A-Z]{2}(-[A-Z0-9]{1,3})?$/;
export const CURRENCY_PATTERN = /^[A-Z]{3}$/;
export const PROMO_PATTERN = /^[A-Z0-9_-]{0,32}$/;
export const ORDER_PRIORITIES = ["standard", "express", "wholesale"];

export class ValidationError extends Error {
  constructor(fields) {
    const ordered = Object.keys(fields ?? {})
      .sort()
      .map((key) => `${key}: ${fields[key]}`)
      .join("; ");
    super(ordered || "validation failed");
    this.name = "ValidationError";
    this.fields = { ...(fields ?? {}) };
  }
}

function isPlainObject(value) {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function checkField(value, spec) {
  if (spec.type === "string") {
    if (typeof value !== "string") return "must be a string";
    const text = value.trim();
    if (spec.required && !text) return "must not be empty";
    if (spec.enum && !spec.enum.includes(text)) return `must be one of ${spec.enum.join(", ")}`;
    if (spec.pattern && text && !spec.pattern.test(text)) return "has an invalid format";
    if (spec.maxLength !== undefined && text.length > spec.maxLength) {
      return `must be at most ${spec.maxLength} characters`;
    }
    if (spec.minLength !== undefined && text.length < spec.minLength) {
      return `must be at least ${spec.minLength} characters`;
    }
    return null;
  }
  if (spec.type === "int") {
    if (!Number.isInteger(value)) return "must be an integer";
    if (spec.minimum !== undefined && value < spec.minimum) return `must be at least ${spec.minimum}`;
    if (spec.maximum !== undefined && value > spec.maximum) return `must be at most ${spec.maximum}`;
    return null;
  }
  if (spec.type === "number") {
    if (typeof value !== "number" || !Number.isFinite(value)) return "must be a number";
    if (spec.minimum !== undefined && value < spec.minimum) return `must be at least ${spec.minimum}`;
    if (spec.maximum !== undefined && value > spec.maximum) return `must be at most ${spec.maximum}`;
    return null;
  }
  if (spec.type === "bool") {
    return typeof value === "boolean" ? null : "must be a boolean";
  }
  if (spec.type === "object") {
    return isPlainObject(value) ? null : "must be an object";
  }
  if (spec.type === "list") {
    return Array.isArray(value) ? null : "must be a list";
  }
  return null;
}

export function validateFields(payload, specs) {
  const failures = {};
  for (const [field, spec] of Object.entries(specs)) {
    const value = payload?.[field];
    if (value === undefined || value === null) {
      if (spec.required) failures[field] = "is required";
      continue;
    }
    const problem = checkField(value, spec);
    if (problem) failures[field] = problem;
  }
  if (Object.keys(failures).length > 0) {
    throw new ValidationError(failures);
  }
}

export function parseJsonObject(raw, { maxBytes = 1_000_000 } = {}) {
  const text = Buffer.isBuffer(raw) ? raw.toString("utf8") : String(raw ?? "");
  if (Buffer.byteLength(text, "utf8") > maxBytes) {
    throw new ValidationError({ _body: `must be at most ${maxBytes} bytes` });
  }
  if (!text.trim()) {
    throw new ValidationError({ _body: "must not be empty" });
  }
  let parsed;
  try {
    parsed = JSON.parse(text);
  } catch (error) {
    throw new ValidationError({ _body: `is not valid json: ${error.message}` });
  }
  if (!isPlainObject(parsed)) {
    throw new ValidationError({ _body: "must be a json object" });
  }
  return parsed;
}

export function validateSku(raw) {
  const text = typeof raw === "string" ? raw.trim() : "";
  if (!SKU_PATTERN.test(text)) throw new ValidationError({ sku: "has an invalid format" });
  return text;
}

export function validateQuantity(raw, { minimum = 1, maximum = 10_000 } = {}) {
  if (!Number.isInteger(raw) || raw < minimum || raw > maximum) {
    throw new ValidationError({ qty: `must be an integer between ${minimum} and ${maximum}` });
  }
  return raw;
}

export function validateRegion(raw) {
  const text = typeof raw === "string" ? raw.trim() : "";
  if (!text) return "";
  if (!REGION_PATTERN.test(text)) throw new ValidationError({ region: "has an invalid format" });
  return text;
}

export function validateCurrency(raw) {
  const text = typeof raw === "string" && raw.trim() ? raw.trim().toUpperCase() : "USD";
  if (!CURRENCY_PATTERN.test(text)) {
    throw new ValidationError({ currency: "must be a 3-letter ISO code" });
  }
  return text;
}

export function validateOrderPayload(payload) {
  validateFields(payload, {
    sku: { type: "string", required: true, pattern: SKU_PATTERN },
    qty: { type: "int", minimum: 1, maximum: 10_000 },
    promo_code: { type: "string", maxLength: 32 },
    region: { type: "string", pattern: REGION_PATTERN },
    priority: { type: "string", enum: ORDER_PRIORITIES },
  });
  const promoRaw = typeof payload?.promo_code === "string" ? payload.promo_code.trim().toUpperCase() : "";
  if (!PROMO_PATTERN.test(promoRaw)) {
    throw new ValidationError({ promo_code: "has an invalid format" });
  }
  const qty = validateQuantity(payload.qty === undefined ? 1 : payload.qty);
  const priorityRaw = typeof payload?.priority === "string" && payload.priority.trim() ? payload.priority.trim().toLowerCase() : "standard";
  if (!ORDER_PRIORITIES.includes(priorityRaw)) {
    throw new ValidationError({ priority: `must be one of ${ORDER_PRIORITIES.join(", ")}` });
  }
  return {
    sku: validateSku(payload.sku),
    qty,
    promoCode: promoRaw,
    region: validateRegion(payload.region ?? ""),
    priority: priorityRaw,
    orderId: typeof payload?.order_id === "string" ? payload.order_id.trim() : "",
  };
}

export function validatePaymentPayload(payload) {
  validateFields(payload, {
    order_ref: { type: "string", required: true, minLength: 1, maxLength: 128 },
    amount_cents: { type: "int", required: true, minimum: 1 },
    idempotency_key: { type: "string", required: true, minLength: 1, maxLength: 128 },
    currency: { type: "string", pattern: CURRENCY_PATTERN },
  });
  return {
    orderRef: String(payload.order_ref).trim(),
    amountCents: Number(payload.amount_cents),
    currency: validateCurrency(payload.currency ?? "USD"),
    idempotencyKey: String(payload.idempotency_key).trim(),
  };
}

export function validateReservePayload(payload) {
  validateFields(payload, {
    sku: { type: "string", required: true, pattern: SKU_PATTERN },
    qty: { type: "int", required: true, minimum: 1, maximum: 10_000 },
    order_id: { type: "string", required: true, minLength: 1, maxLength: 128 },
  });
  return {
    sku: String(payload.sku).trim(),
    qty: Number(payload.qty),
    orderId: String(payload.order_id).trim(),
  };
}

export function validateAddress(raw) {
  validateFields(raw, {
    line1: { type: "string", required: true, minLength: 3, maxLength: 120 },
    city: { type: "string", required: true, minLength: 1, maxLength: 80 },
    region: { type: "string", required: true, pattern: REGION_PATTERN },
    postal_code: { type: "string", required: true, maxLength: 16 },
    country: { type: "string", enum: ["US", "DE", "GB"] },
  });
  return {
    line1: raw.line1.trim(),
    city: raw.city.trim(),
    region: raw.region.trim(),
    postalCode: raw.postal_code.trim().toUpperCase(),
    country: raw.country ?? "US",
  };
}

export class ErrorCollector {
  constructor() {
    this.failures = {};
  }

  add(field, message) {
    if (!(field in this.failures)) this.failures[field] = message;
  }

  capture(fn) {
    try {
      return fn();
    } catch (error) {
      if (error instanceof ValidationError) {
        for (const [field, message] of Object.entries(error.fields)) {
          this.add(field, message);
        }
        return undefined;
      }
      throw error;
    }
  }

  raiseIfAny() {
    if (Object.keys(this.failures).length > 0) {
      throw new ValidationError(this.failures);
    }
  }
}
