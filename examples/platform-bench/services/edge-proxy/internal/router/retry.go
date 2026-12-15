package router

import (
	"net/http"
	"time"
)

// RetryPolicy controls safe-method retries for failed upstream forwards.
type RetryPolicy struct {
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
}

// DefaultRetryPolicy retries idempotent requests up to three attempts.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{MaxAttempts: 3, BaseDelay: 40 * time.Millisecond, MaxDelay: 400 * time.Millisecond}
}

// RetryableMethod reports whether a method may be retried safely. Only GET,
// HEAD and OPTIONS are idempotent by HTTP semantics; POST is never replayed
// because checkout and payment writes are not safe to duplicate.
func RetryableMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}

// RetryableStatus reports whether an upstream status indicates a transient
// gateway/availability failure worth retrying.
func RetryableStatus(status int) bool {
	switch status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// Delay computes the exponential backoff for a zero-based failed attempt.
func (p RetryPolicy) Delay(attempt int) time.Duration {
	base := p.BaseDelay
	if base <= 0 {
		base = 25 * time.Millisecond
	}
	maxDelay := p.MaxDelay
	if maxDelay <= 0 {
		maxDelay = 500 * time.Millisecond
	}
	delay := base
	for i := 0; i < attempt; i++ {
		delay *= 2
		if delay >= maxDelay {
			return maxDelay
		}
	}
	if delay > maxDelay {
		return maxDelay
	}
	return delay
}

// Attempts returns the effective attempt count for a request method.
func (p RetryPolicy) Attempts(method string) int {
	if !RetryableMethod(method) {
		return 1
	}
	if p.MaxAttempts <= 0 {
		return 1
	}
	return p.MaxAttempts
}

// ShouldRetry decides whether another attempt is worthwhile after a transport
// error or response status.
func (p RetryPolicy) ShouldRetry(method string, status int, transportErr error, completed int) bool {
	if completed >= p.Attempts(method) {
		return false
	}
	if transportErr != nil {
		return RetryableMethod(method)
	}
	return RetryableMethod(method) && RetryableStatus(status)
}
