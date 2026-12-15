package kit

import (
	"math/rand"
	"strings"
	"time"
)

// Operational chatter templates are realistic background telemetry records a
// production service would emit while a benchmark run is observed. They are
// pure log output: no request state is read or mutated, so a slow or stopped
// chatter goroutine can never affect request handling.
var chatterTemplates = []struct {
	level string
	msg   string
	kind  string
}{
	{"DEBUG", "pool health sample", "pool"},
	{"INFO", "cache gc cycle complete", "cache"},
	{"DEBUG", "upstream probe ok", "upstream"},
	{"INFO", "request queue depth sample", "queue"},
	{"DEBUG", "runtime memory sample", "runtime"},
	{"INFO", "scheduler tick processed", "scheduler"},
	{"WARN", "upstream latency elevated", "upstream"},
	{"DEBUG", "connection keepalive refreshed", "pool"},
}

// ChatterConfig controls StartOperationalChatter.
type ChatterConfig struct {
	Service    string
	Logger     *Logger
	Interval   time.Duration
	Stop       <-chan struct{}
	Seed       int64
	Topic      string
}

// StartOperationalChatter launches a background goroutine emitting realistic
// structured operational logs at the configured interval. It is disabled when
// LOG_NOISE_INTERVAL_MS is 0 (or interval is negative). The returned channel is
// closed when the goroutine exits.
func StartOperationalChatter(cfg ChatterConfig) <-chan struct{} {
	done := make(chan struct{})
	interval := cfg.Interval
	if interval == 0 {
		interval = EnvMillis("LOG_NOISE_INTERVAL_MS", 2000)
	}
	if interval <= 0 {
		close(done)
		return done
	}
	logger := cfg.Logger
	if logger == nil {
		logger = NewLogger(cfg.Service)
	}
	seed := cfg.Seed
	if seed == 0 {
		seed = time.Now().UnixNano() ^ int64(len(cfg.Service))*7919
	}
	topic := cfg.Topic
	if topic == "" {
		topic = cfg.Service
	}
	go func() {
		defer close(done)
		rng := rand.New(rand.NewSource(seed))
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		tick := 0
		for {
			select {
			case <-cfg.Stop:
				return
			case <-ticker.C:
				tick++
				emitChatterSample(logger, topic, tick, rng)
			}
		}
	}()
	return done
}

func emitChatterSample(logger *Logger, topic string, tick int, rng *rand.Rand) {
	tpl := chatterTemplates[rng.Intn(len(chatterTemplates))]
	fields := map[string]any{"component": tpl.kind, "tick": tick}
	switch tpl.kind {
	case "pool":
		fields["open_conns"] = 1 + rng.Intn(8)
		fields["idle_conns"] = rng.Intn(4)
		fields["wait_ms"] = rng.Intn(12)
	case "cache":
		fields["entries"] = 64 + rng.Intn(512)
		fields["evicted"] = rng.Intn(6)
		fields["duration_ms"] = 1 + rng.Intn(25)
	case "upstream":
		fields["target"] = upstreamTarget(rng)
		fields["latency_ms"] = 4 + rng.Intn(180)
		fields["status"] = 200
	case "queue":
		fields["depth"] = rng.Intn(18)
		fields["in_flight"] = rng.Intn(6)
	case "runtime":
		fields["heap_mb"] = 12 + rng.Intn(96)
		fields["goroutines"] = 8 + rng.Intn(40)
	case "scheduler":
		fields["jobs_run"] = rng.Intn(3)
		fields["due"] = 0
	}
	logger.write(tpl.level, "chatter_"+tpl.kind, topic+": "+tpl.msg, fields)
}

func upstreamTarget(rng *rand.Rand) string {
	targets := []string{"catalog", "identity", "inventory", "payments", "shipping"}
	return targets[rng.Intn(len(targets))]
}

// NormalizeLogLevel clamps an arbitrary level string to the four supported
// log levels; unknown values become INFO.
func NormalizeLogLevel(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "DEBUG":
		return "DEBUG"
	case "WARN", "WARNING":
		return "WARN"
	case "ERROR":
		return "ERROR"
	case "INFO", "":
		return "INFO"
	default:
		return "INFO"
	}
}
