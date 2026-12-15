package router

import (
	"crypto/rand"
	"encoding/hex"
	"net"
	"net/http"
	"strings"
)

var hopByHopHeaders = []string{
	"Connection",
	"Proxy-Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

// IsHopByHop reports whether a header is forbidden to forward between hops.
func IsHopByHop(name string) bool {
	for _, header := range hopByHopHeaders {
		if strings.EqualFold(header, name) {
			return true
		}
	}
	return false
}

// SanitizeRequestHeaders prepares outgoing headers for an upstream request:
// hop-by-hop headers are dropped, the correlation ID is propagated, and
// forwarding metadata is appended.
func SanitizeRequestHeaders(src http.Header, requestID, remoteAddr, originalHost string) http.Header {
	dst := make(http.Header, len(src))
	connectionTokens := map[string]bool{}
	for _, value := range src.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			if trimmed := strings.TrimSpace(token); trimmed != "" {
				connectionTokens[strings.ToLower(trimmed)] = true
			}
		}
	}
	for key, values := range src {
		if IsHopByHop(key) || connectionTokens[strings.ToLower(key)] {
			continue
		}
		copied := append([]string(nil), values...)
		dst[key] = copied
	}
	if requestID != "" {
		dst.Set("X-Request-Id", requestID)
	}
	if originalHost != "" {
		dst.Set("X-Forwarded-Host", originalHost)
	}
	dst.Set("X-Forwarded-Proto", "http")
	if host := hostOnly(remoteAddr); host != "" {
		existing := strings.TrimSpace(dst.Get("X-Forwarded-For"))
		if existing == "" {
			dst.Set("X-Forwarded-For", host)
		} else {
			dst.Set("X-Forwarded-For", existing+", "+host)
		}
	}
	return dst
}

// SanitizeResponseHeaders removes hop-by-hop headers from an upstream
// response before it is written to the client.
func SanitizeResponseHeaders(src http.Header) http.Header {
	dst := make(http.Header, len(src))
	for key, values := range src {
		if IsHopByHop(key) {
			continue
		}
		dst[key] = append([]string(nil), values...)
	}
	return dst
}

// CorrelationID returns the incoming request ID or generates one.
func CorrelationID(r *http.Request) string {
	if id := strings.TrimSpace(r.Header.Get("X-Request-Id")); id != "" {
		return id
	}
	return kitRequestID()
}

func kitRequestID() string {
	return "req-" + randomHex(8)
}

func hostOnly(remoteAddr string) string {
	if remoteAddr == "" {
		return ""
	}
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

// StripInternalResponseHeaders removes headers that must not leak from
// upstreams to external clients.
func StripInternalResponseHeaders(headers http.Header) {
	for _, name := range []string{"Server", "X-Powered-By", "X-Internal-Trace"} {
		headers.Del(name)
	}
}

func randomHex(n int) string {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		return "0000000000000000"
	}
	return hex.EncodeToString(raw)
}
