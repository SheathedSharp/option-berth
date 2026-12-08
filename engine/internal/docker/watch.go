package docker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/ports"
)

// Watcher timing. Every value here trades freshness against the cost of a
// refresh, which is a process launch plus a socket round trip to the runtime.service.
const (
	// DefaultRefreshInterval is the least time between two routine refreshes.
	// Refreshes are driven by scans, so this only caps how often scans can ask;
	// the runtime service passes its base scan interval.
	DefaultRefreshInterval = 2 * time.Second
	// DefaultUrgentWait caps how long EnrichContext may wait for an urgent
	// container-list refresh when a brand-new Docker forwarder or hidden-owner
	// port appears while Docker is healthy. A healthy `docker ps` finishes well
	// inside this budget (~30–60ms), avoiding a transient unowned_listener tick
	// without ever letting a wedged Docker stall scans.
	DefaultUrgentWait = 250 * time.Millisecond
	// PSTimeout bounds one background `docker ps`. Nothing waits on it — it
	// only decides how soon a wedged Docker is noticed.
	PSTimeout = 5 * time.Second
	// MinBackoff is the wait after the first failed `docker ps`. Each further
	// failure doubles it up to MaxBackoff; one success resets the schedule.
	MinBackoff = 5 * time.Second
	// MaxBackoff caps the wait between attempts on a Docker that keeps failing.
	MaxBackoff = 5 * time.Minute
	// statsWindow is how long after the last Stats call container stats stay
	// worth collecting. Sampling costs a second per refresh, so it only
	// happens while a scan is actually asking.
	statsWindow = 30 * time.Second
)

// health is the last thing the watcher learnt about Docker.
type health int

const (
	healthUnknown health = iota // no attempt has finished yet
	healthOK                    // the last `docker ps` answered
	healthDown                  // installed, but the last attempt failed or timed out
	healthAbsent                // no docker on PATH
)

// WatcherOptions configures a Watcher. Every field may be left zero.
type WatcherOptions struct {
	// Interval is the least time between routine refreshes; zero means
	// DefaultRefreshInterval.
	Interval time.Duration
	// UrgentWait caps how long EnrichContext waits for an urgent container-list
	// refresh when a newly observed forwarder/hidden-owner port arrives while
	// Docker is healthy. Zero means DefaultUrgentWait; negative disables wait.
	UrgentWait time.Duration
	// Logger receives one debug line per health change. Nil discards them.
	Logger *slog.Logger
	// OnChange runs after a refresh that changed the container list, so the
	// caller can scan again rather than wait for its next tick.
	OnChange func()
	// Now is the clock; zero means time.Now. Tests substitute a manual one.
	Now func() time.Time
}

type statsJob struct {
	gen        uint64
	containers []container
}

// Watcher owns the runtime service's cached view of Docker, off the scan path.
//
// Scans used to run `docker ps` inline, inside the gate that `ports.kill` and
// `state.snapshot` queue behind, so a wedged Docker Desktop that never answered
// cost every scan the whole CLITimeout. Now a scan reads whatever list is cached
// (Enrich, Stats) and pokes the watcher; the watcher refreshes in its own
// goroutine, at most once per Interval, and backs off exponentially while Docker
// fails. Container-list refreshes publish immediately without waiting on the
// 1-second container stats sample, and EnrichContext may wait up to UrgentWait
// for a newly observed forwarder/hidden-owner port while Docker is healthy.
type Watcher struct {
	// Refresh policy and side channels, copied from WatcherOptions.
	interval   time.Duration
	urgentWait time.Duration
	timeout    time.Duration
	now        func() time.Time
	logger     *slog.Logger
	onChange   func()

	// Docker access. Production installs the real CLI; a test replaces one
	// seam without touching the others.
	list     func(context.Context) ([]container, error)
	stats    func([]container) map[string]*ContainerStats
	lookPath func(string) (string, error)

	// poke has one slot: a burst of scans coalesces into one pending refresh.
	poke chan struct{}

	mu sync.Mutex
	// Cached answers. containers is replaced, never modified in place, so a
	// reader may keep the slice after dropping the mutex; statsCache is nil
	// whenever the last attempt failed.
	containers    []container
	statsCache    map[string]*ports.DockerStatsEntry
	statsWantedAt time.Time
	seen          map[int]bool

	// Lifecycle and waiter coordination. listDone is closed and replaced under
	// mu whenever a container-list attempt finishes or Run exits. listGen
	// advances on every completed list attempt; statsGen advances whenever
	// containers change or Docker leaves healthOK so a slow stats sample can
	// never overwrite fresher state.
	running      bool
	listInFlight bool
	listGen      uint64
	statsGen     uint64
	listDone     chan struct{}

	// Refresh schedule. urgent asks for an out-of-band attempt; a backoff
	// still outranks it.
	urgent bool
	// lastAttempt and retryAt bound the routine interval and the backoff.
	lastAttempt time.Time
	retryAt     time.Time
	// failures counts consecutive failures; state is the last verdict.
	failures int
	state    health
	lastErr  error
}

// NewWatcher constructs a Watcher; it stays idle until Run.
func NewWatcher(options WatcherOptions) *Watcher {
	urgentWait := options.UrgentWait
	if urgentWait == 0 {
		urgentWait = DefaultUrgentWait
	} else if urgentWait < 0 {
		urgentWait = 0
	}
	watcher := &Watcher{
		interval:   options.Interval,
		urgentWait: urgentWait,
		timeout:    PSTimeout,
		logger:     options.Logger,
		onChange:   options.OnChange,
		now:        options.Now,
		lookPath:   exec.LookPath,
		list:       listContainersCtx,
		poke:       make(chan struct{}, 1),
		listDone:   make(chan struct{}),
	}
	if watcher.interval <= 0 {
		watcher.interval = DefaultRefreshInterval
	}
	if watcher.logger == nil {
		watcher.logger = slog.New(slog.DiscardHandler)
	}
	if watcher.now == nil {
		watcher.now = time.Now
	}
	return watcher
}

// Run refreshes whenever a scan pokes and a refresh is due, until ctx ends. The
// first refresh starts immediately, so the list is primed before most first
// scans need it. Container stats run in one bounded sibling goroutine owned by
// Run so a 1-second stats sample never delays a fast `docker ps` list refresh.
func (watcher *Watcher) Run(ctx context.Context) {
	watcher.mu.Lock()
	watcher.running = true
	watcher.mu.Unlock()

	statsReq := make(chan statsJob, 1)
	var statsWg sync.WaitGroup
	statsWg.Add(1)
	go func() {
		defer statsWg.Done()
		watcher.runStatsLoop(ctx, statsReq)
	}()
	defer func() {
		close(statsReq)
		statsWg.Wait()
		watcher.mu.Lock()
		watcher.running = false
		watcher.listInFlight = false
		watcher.signalListLocked()
		watcher.mu.Unlock()
	}()

	for {
		if watcher.shouldRefresh() {
			watcher.refreshWithStats(ctx, statsReq)
		}
		select {
		case <-ctx.Done():
			return
		case <-watcher.poke:
		}
	}
}

func (watcher *Watcher) runStatsLoop(ctx context.Context, statsReq <-chan statsJob) {
	for {
		select {
		case <-ctx.Done():
			return
		case job, ok := <-statsReq:
			if !ok {
				return
			}
			sampled := statsEntries(watcher.collectStats(ctx, job.containers))
			if ctx.Err() != nil {
				return
			}
			watcher.recordStats(job.gen, sampled)
		}
	}
}

func (watcher *Watcher) collectStats(ctx context.Context, running []container) map[string]*ContainerStats {
	if watcher.stats != nil {
		return watcher.stats(running)
	}
	return statsForContext(ctx, running)
}

// Poke asks for a refresh. It never blocks, and the refresh only happens if one
// is due.
func (watcher *Watcher) Poke() {
	select {
	case watcher.poke <- struct{}{}:
	default:
	}
}

// Enrich stamps cached container data onto rows and pokes the watcher. It never
// waits on a docker command.
func (watcher *Watcher) Enrich(rows []ports.ListeningPort) {
	watcher.enrich(context.Background(), rows, false)
}

// EnrichContext stamps container data onto rows and pokes the watcher. When a
// newly observed port looks like a Docker forwarder (or has a hidden owner, as
// rootful Linux docker-proxy does for non-root callers) and Docker is healthy,
// it waits up to UrgentWait (bounded by ctx) for the fast container-list
// refresh so startup scans attribute the container immediately instead of
// publishing a transient unowned listener.
func (watcher *Watcher) EnrichContext(ctx context.Context, rows []ports.ListeningPort) {
	if ctx == nil {
		ctx = context.Background()
	}
	watcher.enrich(ctx, rows, true)
}

func (watcher *Watcher) enrich(ctx context.Context, rows []ports.ListeningPort, allowWait bool) {
	watcher.mu.Lock()
	cached := watcher.containers
	published := publishedPorts(cached)
	current := make(map[int]bool, len(rows))
	var candidatePorts []int
	for i := range rows {
		port := rows[i].Port
		current[port] = true
		// Only a port that could plausibly belong to Docker (a known forwarder
		// or a hidden/unattributed owner) warrants an early `docker ps`. Native
		// processes with a visible non-forwarder name never need one.
		if !published[port] && heldByForwarder(&rows[i]) {
			if watcher.seen == nil || !watcher.seen[port] {
				candidatePorts = append(candidatePorts, port)
				if watcher.seen != nil {
					watcher.urgent = true
				}
			}
		}
	}
	watcher.seen = current
	shouldWait := allowWait &&
		len(candidatePorts) > 0 &&
		watcher.running &&
		watcher.urgentWait > 0 &&
		(watcher.state == healthOK || watcher.state == healthUnknown) &&
		!watcher.now().Before(watcher.retryAt)
	if shouldWait && watcher.state == healthOK {
		watcher.urgent = true
	}
	waitCh := watcher.listDone
	startGen := watcher.listGen
	watcher.mu.Unlock()

	watcher.Poke()

	if shouldWait {
		cached = watcher.waitForUrgentList(ctx, waitCh, startGen, candidatePorts, cached)
	}

	enrichFrom(rows, cached)
}

func (watcher *Watcher) waitForUrgentList(
	ctx context.Context,
	waitCh <-chan struct{},
	startGen uint64,
	candidatePorts []int,
	fallback []container,
) []container {
	timer := time.NewTimer(watcher.urgentWait)
	defer timer.Stop()
	cached := fallback
	for {
		select {
		case <-ctx.Done():
			return cached
		case <-timer.C:
			watcher.mu.Lock()
			latest := watcher.containers
			watcher.mu.Unlock()
			return latest
		case <-waitCh:
			watcher.mu.Lock()
			cached = watcher.containers
			done := !watcher.running ||
				(watcher.state != healthOK && watcher.state != healthUnknown) ||
				allPortsPublished(cached, candidatePorts) ||
				(!watcher.urgent && !watcher.listInFlight && watcher.listGen > startGen)
			nextCh := watcher.listDone
			needPoke := !done && watcher.urgent
			watcher.mu.Unlock()
			if done {
				return cached
			}
			waitCh = nextCh
			if needPoke {
				watcher.Poke()
			}
		}
	}
}

func allPortsPublished(containers []container, portsToCheck []int) bool {
	if len(portsToCheck) == 0 {
		return true
	}
	published := publishedPorts(containers)
	for _, port := range portsToCheck {
		if !published[port] {
			return false
		}
	}
	return true
}

// Stats returns the container stats cached by the last refresh, keyed by
// container name, and keeps the watcher sampling them for statsWindow. It never
// runs a docker command; nil means nothing is cached yet.
func (watcher *Watcher) Stats() map[string]*ports.DockerStatsEntry {
	watcher.mu.Lock()
	requestedAt := watcher.now()
	// A request outside the window restarts it, and that needs a fresh sample
	// rather than whatever happens to be cached.
	if watcher.statsWantedAt.IsZero() || requestedAt.Sub(watcher.statsWantedAt) >= statsWindow {
		watcher.urgent = true
	}
	watcher.statsWantedAt = requestedAt
	cached := watcher.statsCache
	watcher.mu.Unlock()
	watcher.Poke()
	return cached
}

// Healthy reports whether the last `docker ps` answered. Callers use it to skip
// optional docker calls, such as the container graph, while Docker is silent.
func (watcher *Watcher) Healthy() bool {
	watcher.mu.Lock()
	defer watcher.mu.Unlock()
	return watcher.state == healthOK
}

// shouldRefresh reports whether a refresh belongs now: a backoff that has not
// expired outranks both urgency and the interval.
func (watcher *Watcher) shouldRefresh() bool {
	watcher.mu.Lock()
	defer watcher.mu.Unlock()
	now := watcher.now()
	if now.Before(watcher.retryAt) {
		return false
	}
	if watcher.urgent || watcher.lastAttempt.IsZero() {
		return true
	}
	return now.Sub(watcher.lastAttempt) >= watcher.interval
}

// refresh runs one synchronous `docker ps` — plus inline stats when wanted —
// used by unit tests that step the watcher directly without starting Run.
func (watcher *Watcher) refresh(ctx context.Context) {
	watcher.refreshWithStats(ctx, nil)
}

// refreshWithStats runs one `docker ps`, publishes the container list
// immediately so attribution never waits on container stats, and then either
// dispatches stats sampling to Run's sibling worker or runs it inline when
// stepped directly in tests.
func (watcher *Watcher) refreshWithStats(ctx context.Context, statsReq chan statsJob) {
	wantStats := watcher.beginAttempt()

	// Not installed is not a failure: no exec, no backoff, no noise. LookPath
	// is a few stat calls, cheap enough to repeat, so a docker installed later
	// is picked up on the next refresh.
	if _, err := watcher.lookPath("docker"); err != nil {
		watcher.recordAbsent()
		return
	}

	running, err, timedOut := watcher.callList(ctx)
	if ctx.Err() != nil {
		watcher.mu.Lock()
		watcher.listInFlight = false
		watcher.signalListLocked()
		watcher.mu.Unlock()
		return // shutting down; this attempt says nothing about Docker
	}
	if err != nil {
		if timedOut {
			err = fmt.Errorf("`docker ps` did not answer within %s", watcher.timeout)
		}
		watcher.recordFailure(err)
		return
	}

	gen := watcher.recordContainers(running)
	if !wantStats {
		return
	}
	if statsReq == nil {
		sampled := statsEntries(watcher.collectStats(ctx, running))
		if ctx.Err() != nil {
			return
		}
		watcher.recordStats(gen, sampled)
		return
	}
	job := statsJob{gen: gen, containers: slices.Clone(running)}
	// Replace any older queued stats job so a burst of container changes always
	// samples the latest generation once the current sample finishes.
	select {
	case <-statsReq:
	default:
	}
	select {
	case statsReq <- job:
	default:
	}
}

// beginAttempt marks an attempt as started and answers whether stats were wanted
// for it. Clearing urgency here means a request arriving during the refresh asks
// for another one.
func (watcher *Watcher) beginAttempt() bool {
	watcher.mu.Lock()
	defer watcher.mu.Unlock()
	watcher.urgent = false
	watcher.listInFlight = true
	now := watcher.now()
	watcher.lastAttempt = now
	return !watcher.statsWantedAt.IsZero() && now.Sub(watcher.statsWantedAt) < statsWindow
}

// callList runs `docker ps` under the probe timeout and reports whether the
// timeout is what ended it.
func (watcher *Watcher) callList(ctx context.Context) ([]container, error, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, watcher.timeout)
	defer cancel()
	running, err := watcher.list(probeCtx)
	return running, err, errors.Is(probeCtx.Err(), context.DeadlineExceeded)
}

func (watcher *Watcher) signalListLocked() {
	close(watcher.listDone)
	watcher.listDone = make(chan struct{})
}

// recordFailure keeps the last good list, stops serving stats and waits out the
// next backoff step.
func (watcher *Watcher) recordFailure(err error) {
	watcher.mu.Lock()
	watcher.listInFlight = false
	watcher.failures++
	wait := backoffFor(watcher.failures)
	watcher.retryAt = watcher.now().Add(wait)
	was := watcher.state
	watcher.state = healthDown
	watcher.lastErr = err
	watcher.statsCache = nil
	watcher.listGen++
	watcher.statsGen++
	watcher.signalListLocked()
	watcher.mu.Unlock()

	// One line per transition, not per attempt: a Docker that stays down for an
	// hour would otherwise fill the log.
	if was != healthDown {
		watcher.logger.Debug("docker is not answering; scans keep the last container list",
			"error", err, "retry_in", wait)
	}
}

// recordContainers publishes the newly listed containers immediately, wakes any
// EnrichContext waiter, and resets backoff without waiting on container stats.
func (watcher *Watcher) recordContainers(running []container) uint64 {
	watcher.mu.Lock()
	watcher.listInFlight = false
	was, failedAttempts := watcher.state, watcher.failures
	watcher.state = healthOK
	watcher.failures = 0
	watcher.retryAt = time.Time{}
	watcher.lastErr = nil
	changed := !reflect.DeepEqual(watcher.containers, running)
	watcher.containers = running
	watcher.listGen++
	if changed {
		watcher.statsGen++
	}
	gen := watcher.statsGen
	watcher.signalListLocked()
	watcher.mu.Unlock()

	if was == healthDown {
		watcher.logger.Debug("docker is answering again", "failed_attempts", failedAttempts)
	}
	if changed {
		watcher.announce()
	}
	return gen
}

// recordStats stores one container stats sample if the watcher is still healthy
// on the same container generation; a stale sample can never resurrect dropped
// stats after a failure or container list change.
func (watcher *Watcher) recordStats(gen uint64, sampled map[string]*ports.DockerStatsEntry) {
	watcher.mu.Lock()
	defer watcher.mu.Unlock()
	if watcher.state != healthOK || watcher.statsGen != gen {
		return
	}
	watcher.statsCache = sampled
}

// recordAbsent drops the cached list: with no docker on PATH there is nothing
// left to attribute ports to.
func (watcher *Watcher) recordAbsent() {
	watcher.mu.Lock()
	watcher.listInFlight = false
	was := watcher.state
	hadContainers := len(watcher.containers) > 0
	watcher.state = healthAbsent
	watcher.failures = 0
	watcher.retryAt = time.Time{}
	watcher.lastErr = nil
	watcher.containers = nil
	watcher.statsCache = nil
	watcher.listGen++
	watcher.statsGen++
	watcher.signalListLocked()
	watcher.mu.Unlock()

	if was != healthAbsent {
		watcher.logger.Debug("docker CLI not found; container enrichment is off")
	}
	if hadContainers {
		watcher.announce()
	}
}

// announce tells the caller the container list changed, so it can scan again
// instead of waiting for its next tick.
func (watcher *Watcher) announce() {
	if watcher.onChange != nil {
		watcher.onChange()
	}
}

// backoffFor is the wait after the n-th consecutive failure: MinBackoff, doubled
// once per further failure, capped at MaxBackoff.
func backoffFor(failures int) time.Duration {
	wait := MinBackoff
	for attempt := 1; attempt < failures; attempt++ {
		if wait >= MaxBackoff/2 {
			return MaxBackoff
		}
		wait *= 2
	}
	return wait
}
