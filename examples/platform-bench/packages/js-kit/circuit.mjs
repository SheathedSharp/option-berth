// Circuit breaker and retry helpers for Node services.

export class CircuitOpenError extends Error {
  constructor(name, retryInMs = 0) {
    super(`circuit ${name} is open (retry in ${retryInMs}ms)`);
    this.name = "CircuitOpenError";
    this.circuit = name;
    this.retryInMs = Math.max(0, retryInMs);
  }
}

export class CircuitBreaker {
  constructor(name, { failureThreshold = 5, recoveryTimeoutMs = 10_000, halfOpenMaxCalls = 1, now = Date.now } = {}) {
    this.name = name;
    this.failureThreshold = Math.max(1, failureThreshold);
    this.recoveryTimeoutMs = Math.max(1, recoveryTimeoutMs);
    this.halfOpenMaxCalls = Math.max(1, halfOpenMaxCalls);
    this._now = now;
    this._state = "closed";
    this._failures = 0;
    this._openedAt = 0;
    this._halfOpenInFlight = 0;
    this._successes = 0;
    this._totalFailures = 0;
    this._rejections = 0;
  }

  get state() {
    this._advance();
    return this._state;
  }

  _advance() {
    if (this._state === "open" && this._now() - this._openedAt >= this.recoveryTimeoutMs) {
      this._state = "half_open";
      this._halfOpenInFlight = 0;
    }
  }

  allow() {
    this._advance();
    if (this._state === "closed") return true;
    if (this._state === "open") {
      this._rejections += 1;
      return false;
    }
    if (this._halfOpenInFlight < this.halfOpenMaxCalls) {
      this._halfOpenInFlight += 1;
      return true;
    }
    this._rejections += 1;
    return false;
  }

  retryInMs() {
    this._advance();
    if (this._state !== "open") return 0;
    return Math.max(0, this.recoveryTimeoutMs - (this._now() - this._openedAt));
  }

  recordSuccess() {
    this._successes += 1;
    this._failures = 0;
    this._state = "closed";
    this._halfOpenInFlight = 0;
  }

  recordFailure() {
    this._totalFailures += 1;
    if (this._state === "half_open") {
      this._trip();
      return;
    }
    if (this._state === "open") return;
    this._failures += 1;
    if (this._failures >= this.failureThreshold) {
      this._trip();
    }
  }

  _trip() {
    this._state = "open";
    this._openedAt = this._now();
    this._halfOpenInFlight = 0;
  }

  trip() {
    this._trip();
  }

  reset() {
    this._state = "closed";
    this._failures = 0;
    this._halfOpenInFlight = 0;
  }

  async call(fn) {
    if (!this.allow()) {
      throw new CircuitOpenError(this.name, this.retryInMs());
    }
    try {
      const result = await fn();
      this.recordSuccess();
      return result;
    } catch (error) {
      this.recordFailure();
      throw error;
    }
  }

  snapshot() {
    this._advance();
    return {
      name: this.name,
      state: this._state,
      failures: this._failures,
      recovery_timeout_ms: this.recoveryTimeoutMs,
      successes: this._successes,
      total_failures: this._totalFailures,
      rejections: this._rejections,
    };
  }
}

export function backoffDelay(attempt, { baseDelayMs = 50, maxDelayMs = 2000, jitter = 0.25, random = Math.random } = {}) {
  const safeAttempt = Math.max(0, attempt);
  const delay = Math.min(maxDelayMs, baseDelayMs * 2 ** safeAttempt);
  if (jitter <= 0) return delay;
  const factor = 1 - jitter + 2 * jitter * random();
  return Math.max(0, Math.min(maxDelayMs, delay * factor));
}

export function isTransientError(error) {
  if (!error) return false;
  if (error.name === "AbortError" || error.name === "TimeoutError") return true;
  const code = error.code ?? error.cause?.code;
  if (["ECONNREFUSED", "ECONNRESET", "ETIMEDOUT", "EPIPE", "EAI_AGAIN", "UND_ERR_CONNECT_TIMEOUT"].includes(code)) {
    return true;
  }
  if (Number.isInteger(error.status)) {
    return [408, 425, 429, 500, 502, 503, 504].includes(error.status);
  }
  return false;
}

export async function retryCall(fn, {
  attempts = 3,
  baseDelayMs = 50,
  maxDelayMs = 500,
  retryOn = isTransientError,
  sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms)),
  jitter = 0.25,
  random = Math.random,
  breaker = null,
} = {}) {
  const limit = Math.max(1, attempts);
  let lastError;
  for (let attempt = 1; attempt <= limit; attempt += 1) {
    if (breaker && !breaker.allow()) {
      throw new CircuitOpenError(breaker.name, breaker.retryInMs());
    }
    try {
      const result = await fn(attempt);
      if (breaker) breaker.recordSuccess();
      return result;
    } catch (error) {
      lastError = error;
      if (breaker) breaker.recordFailure();
      if (!retryOn(error) || attempt === limit) {
        throw error;
      }
      await sleep(backoffDelay(attempt - 1, { baseDelayMs, maxDelayMs, jitter, random }));
    }
  }
  throw lastError;
}
