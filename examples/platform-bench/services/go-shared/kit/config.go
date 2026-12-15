package kit

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"time"
)

// ErrMissingPort is returned by RequirePort when PORT is absent or not a
// positive integer.
var ErrMissingPort = errors.New("positive integer PORT required")

// Env returns the trimmed environment value, or fallback when unset/empty.
func Env(name, fallback string) string {
	if raw := strings.TrimSpace(os.Getenv(name)); raw != "" {
		return raw
	}
	return fallback
}

// EnvInt parses an integer environment variable and returns fallback when the
// variable is unset or malformed.
func EnvInt(name string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return value
}

// EnvInt64 parses a base-10 int64 environment variable.
func EnvInt64(name string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fallback
	}
	return value
}

// EnvFloat parses a float environment variable.
func EnvFloat(name string, fallback float64) float64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return fallback
	}
	return value
}

// EnvBool parses a boolean environment variable (1/true/yes/on).
func EnvBool(name string, fallback bool) bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
	if raw == "" {
		return fallback
	}
	switch raw {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

// EnvDuration parses a Go duration environment variable.
func EnvDuration(name string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := time.ParseDuration(raw)
	if err != nil {
		return fallback
	}
	return value
}

// EnvMillis parses a millisecond count and returns a Duration.
func EnvMillis(name string, fallback time.Duration) time.Duration {
	ms := EnvInt(name, int(fallback/time.Millisecond))
	if ms < 0 {
		ms = 0
	}
	return time.Duration(ms) * time.Millisecond
}

// RequirePort reads PORT and validates that it is a positive integer.
func RequirePort() (int, error) {
	raw := strings.TrimSpace(os.Getenv("PORT"))
	port, err := strconv.Atoi(raw)
	if err != nil || port <= 0 {
		return 0, ErrMissingPort
	}
	return port, nil
}

// ResolveBenchPath resolves an environment-named path relative to benchRoot.
func ResolveBenchPath(envName, defaultRel, benchRoot string) string {
	raw := strings.TrimSpace(os.Getenv(envName))
	if raw == "" {
		raw = defaultRel
	}
	if strings.HasPrefix(raw, "/") {
		return raw
	}
	return strings.TrimRight(benchRoot, "/") + "/" + raw
}

// LoggerConfig captures common logging knobs read at startup.
type LoggerConfig struct {
	Level      string
	Format     string
	ChatterMS  int
	SampleRate float64
}

// LoadLoggerConfig reads logging-related environment variables.
func LoadLoggerConfig() LoggerConfig {
	return LoggerConfig{
		Level:      strings.ToUpper(Env("LOG_LEVEL", "INFO")),
		Format:     Env("LOG_FORMAT", "json"),
		ChatterMS:  EnvInt("LOG_NOISE_INTERVAL_MS", 2000),
		SampleRate: EnvFloat("LOG_SAMPLE_RATE", 1.0),
	}
}
