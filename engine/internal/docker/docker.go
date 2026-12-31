package docker

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/ports"
)

// container is one row of `docker ps`, in the order psFormat asks for it.
type container struct {
	name           string        // Names
	image          string        // Image
	portMappings   []portMapping // Ports, already parsed
	composeService string        // label com.docker.compose.service
	composeProject string        // label com.docker.compose.project
	// composeWorkingDir is where `docker compose` was run, from label
	// com.docker.compose.project.working_dir. The group resolver uses it to
	// merge a Compose project into the git checkout it belongs to.
	composeWorkingDir string
	state             string // State (running, exited, restarting, ...)
	status            string // Status (Up 2 hours, Exited (137) 5 seconds ago, ...)
}

// portMapping is one published pair from `docker ps`'s Ports column: the port
// on the host, and the port it forwards to inside the container.
type portMapping struct {
	address  netip.Addr
	protocol string
	hostPort int
	toPort   int
}

// EnrichPorts marks the rows Docker publishes. It asks Docker inline, bounded
// by CLITimeout, which suits a one-shot CLI command; the runtime service holds a Watcher
// instead so no scan waits on Docker. A missing or unanswering Docker leaves
// every row as it was — an absent fact, not a native one.
func EnrichPorts(pp []ports.ListeningPort) {
	if containers, err := listContainers(); err == nil {
		enrichFrom(pp, containers)
	}
}

// Host listeners are TCP sockets. UDP publications remain visible in
// container inventory but cannot explain a TCP listener.
func (m portMapping) tcp() bool { return m.protocol == "" || m.protocol == "tcp" }

// publishedPorts is the set of TCP host ports these containers publish.
func publishedPorts(containers []container) map[int]bool {
	published := map[int]bool{}
	for _, running := range containers {
		for _, mapping := range running.portMappings {
			if mapping.tcp() {
				published[mapping.hostPort] = true
			}
		}
	}
	return published
}

// enrichFrom stamps the rows a container really publishes: the container's
// identity, image and compose labels. It reads the container list and nothing
// else, so a Watcher can hand it a cached list and pay no copy.
//
// A port the list claims while some other process holds it is left alone; that
// is heldByForwarder's rule and the reason the claim is checked at all.
func enrichFrom(pp []ports.ListeningPort, containers []container) {
	if len(containers) == 0 {
		return
	}

	// Different containers can publish the same port on different addresses.
	owners := make(map[int][]portOwner, len(containers))
	for i := range containers {
		for _, mapping := range containers[i].portMappings {
			if mapping.tcp() {
				owners[mapping.hostPort] = append(owners[mapping.hostPort], portOwner{&containers[i], mapping})
			}
		}
	}

	// A row is stamped only when two things hold: the cached list claims the
	// port, and the process actually holding it is Docker's own forwarder. The
	// second check is issue #95 — while Docker is not answering the watcher
	// keeps serving its last good list, so the claim alone can be stale, and
	// stamping on it would make `ports.kill` run `docker stop` against a
	// container that no longer owns the port instead of signalling the native
	// process that does.
	for i := range pp {
		found, claimed := listenerOwner(&pp[i], owners[pp[i].Port])
		if claimed && heldByForwarder(&pp[i]) {
			stampContainer(&pp[i], found)
		}
	}
}

// portOwner is which container publishes a host port, and through which
// mapping. The two travel together because a row needs both.
type portOwner struct {
	container *container
	mapping   portMapping
}

// A merged listener can cover several addresses. Attribute it only when
// matching publications agree on the container and the destination port.
func listenerOwner(row *ports.ListeningPort, candidates []portOwner) (portOwner, bool) {
	var owner portOwner
	for _, candidate := range candidates {
		if !matchesListener(row, candidate.mapping.address) {
			continue
		}
		if owner.container != nil && (owner.container != candidate.container || owner.mapping.toPort != candidate.mapping.toPort) {
			return portOwner{}, false
		}
		owner = candidate
	}
	return owner, owner.container != nil
}

func matchesListener(row *ports.ListeningPort, published netip.Addr) bool {
	if !published.IsValid() || (row.BindAddress == "" && len(row.BindAddresses) == 0) {
		return true
	}
	matches := func(bind string) bool {
		ip, err := netip.ParseAddr(bind)
		return err == nil && (published == ip || (published.IsUnspecified() && published.BitLen() == ip.BitLen()))
	}
	if matches(row.BindAddress) {
		return true
	}
	for _, bind := range row.BindAddresses {
		if matches(bind) {
			return true
		}
	}
	return false
}

// stampContainer copies one container's identity onto a listening row.
func stampContainer(row *ports.ListeningPort, found portOwner) {
	row.Type = ports.PortTypeDocker
	row.DockerContainer = found.container.name
	row.DockerImage = found.container.image
	row.DockerComposeService = found.container.composeService
	row.DockerComposeProject = found.container.composeProject
	row.DockerComposeWorkingDir = found.container.composeWorkingDir
	row.DockerContainerPort = found.mapping.toPort
}

// ContainerStats is what one container is using. Every field is (re)set
// together by one measurement pass, so a partially filled value means the
// container stopped answering halfway.
type ContainerStats struct {
	CPUPercent float64 // share of host CPU, scaled by online CPUs
	MemoryRSS  int64   // resident bytes
	PIDs       int     // processes inside the container
	State      string  // running, exited, …
	Uptime     string  // how long ago it started, rendered for a human
}

// dockerSocket is where the Docker Engine API listens on a local install.
const dockerSocket = "/var/run/docker.sock"

// apiCPUSample is one CPU counter snapshot. The stats response carries two of
// them — the current one and the one taken before it — and a percentage is
// computed from the difference, which is why both counters are kept.
type apiCPUSample struct {
	CPUUsage       apiCPUUsage `json:"cpu_usage"`
	SystemCPUUsage uint64      `json:"system_cpu_usage"`
	OnlineCPUs     int         `json:"online_cpus"`
}

// apiCPUUsage is the container's own CPU counter.
type apiCPUUsage struct {
	TotalUsage uint64 `json:"total_usage"`
}

// apiStatsResponse matches the Docker Engine /containers/{id}/stats response,
// keeping only the fields this package reports.
type apiStatsResponse struct {
	CPUStats    apiCPUSample   `json:"cpu_stats"`
	PrecpuStats apiCPUSample   `json:"precpu_stats"`
	MemoryStats apiMemoryUsage `json:"memory_stats"`
	PidsStats   apiPidsUsage   `json:"pids_stats"`
}

// apiMemoryUsage is the memory section of a stats response. Usage is the
// container's resident total, which is the number reported as MemoryRSS.
type apiMemoryUsage struct {
	Usage uint64 `json:"usage"`
}

// apiPidsUsage is the pids section of a stats response.
type apiPidsUsage struct {
	Current int `json:"current"`
}

// containerState is the two fields of a container's State object this package
// reports, read from the Docker Engine's /containers/{id}/json.
type containerState struct {
	Status    string `json:"Status"`
	StartedAt string `json:"StartedAt"`
}

// apiInspectResponse is the part of /containers/{id}/json this package uses.
type apiInspectResponse struct {
	State containerState `json:"State"`
}

// AllContainerStatsAsEntries returns stats for all containers as ports.DockerStatsEntry map.
func AllContainerStatsAsEntries() map[string]*ports.DockerStatsEntry {
	return statsEntries(AllContainerStats())
}

// statsEntries converts per-container stats to the shape ports.EnrichStats
// takes. No stats at all is nil rather than an empty map, so a caller can tell
// "nothing sampled" from "sampled, nothing running".
func statsEntries(allStats map[string]*ContainerStats) map[string]*ports.DockerStatsEntry {
	if len(allStats) == 0 {
		return nil
	}
	entries := make(map[string]*ports.DockerStatsEntry, len(allStats))
	for name, measured := range allStats {
		entries[name] = &ports.DockerStatsEntry{
			CPUPercent: measured.CPUPercent,
			MemoryRSS:  measured.MemoryRSS,
			PIDs:       measured.PIDs,
			State:      measured.State,
			Uptime:     measured.Uptime,
		}
	}
	return entries
}

// AllContainerStats samples every running container, listing them first.
func AllContainerStats() map[string]*ContainerStats {
	listed, err := listContainers()
	if err != nil {
		return map[string]*ContainerStats{}
	}
	return statsFor(listed)
}

// statsFor samples the given containers.
//
// On Linux the Engine API over the local socket is used, one request per
// container in parallel: /stats?stream=false makes the runtime service collect a CPU
// sample for about a second before answering, so serialising the calls would
// cost a second per container. Everything else — Windows, or a host with no
// socket (Docker Desktop forwards through it only for some configurations) —
// falls back to the `docker stats` CLI, which does the same sampling itself.
func statsFor(containers []container) map[string]*ContainerStats {
	return statsForContext(context.Background(), containers)
}

func statsForContext(ctx context.Context, containers []container) map[string]*ContainerStats {
	sampled := make(map[string]*ContainerStats)
	if len(containers) == 0 || ctx.Err() != nil {
		return sampled
	}
	if !hasEngineSocket() {
		return allContainerStatsCLIContext(ctx)
	}
	for name, measured := range sampleViaAPIContext(ctx, containers) {
		sampled[name] = measured
	}
	return sampled
}

// hasEngineSocket reports whether the Engine API is reachable over the local
// socket, which is the only way this path talks to Docker.
func hasEngineSocket() bool {
	if runtime.GOOS == "windows" {
		return false
	}
	_, err := os.Stat(dockerSocket)
	return err == nil
}

// sampleViaAPI asks the Engine API about every container at once and returns
// the ones that answered. A container whose request failed is simply absent.
func sampleViaAPIContext(ctx context.Context, containers []container) map[string]*ContainerStats {
	type sample struct {
		name     string
		measured *ContainerStats
	}
	answered := make(chan sample, len(containers))
	for _, running := range containers {
		go func(name string) {
			answered <- sample{name: name, measured: fetchContainerStatsAPIContext(ctx, name)}
		}(running.name)
	}

	sampled := make(map[string]*ContainerStats, len(containers))
	for range containers {
		got := <-answered
		if got.measured != nil {
			sampled[got.name] = got.measured
		}
	}
	return sampled
}

// Timeouts for the two Engine API calls one container needs. A stats request
// makes the runtime service collect a CPU sample, so it is allowed longer than the
// inspect call that only reads metadata.
const (
	statsRequestTimeout   = 5 * time.Second
	inspectRequestTimeout = 2 * time.Second
)

// fetchContainerStatsAPIContext samples one container over the Docker socket. A
// nil result means the container did not answer or ctx ended, which the caller
// reports as an absent row rather than as a container with zero usage.
func fetchContainerStatsAPIContext(ctx context.Context, name string) *ContainerStats {
	body, err := dockerAPIGetContext(ctx, "/containers/"+name+"/stats?stream=false", statsRequestTimeout)
	if err != nil {
		return nil
	}
	var payload apiStatsResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil
	}
	stats := measurements(payload)

	// State and start time live on a different endpoint. Losing it costs the
	// row its state and uptime, not its numbers, so the failure is not fatal.
	described, err := dockerAPIGetContext(ctx, "/containers/"+name+"/json", inspectRequestTimeout)
	if err != nil {
		return stats
	}
	var inspect apiInspectResponse
	if err := json.Unmarshal(described, &inspect); err != nil {
		return stats
	}
	stats.State = inspect.State.Status
	stats.Uptime = computeContainerUptime(inspect.State.StartedAt)
	return stats
}

// dockerAPIGetContext performs one HTTP/1.0 GET against the Docker socket and
// returns the response body. Both ctx cancellation and the timeout abort an
// in-flight read immediately so shutdown never waits out a 1s stats sample.
func dockerAPIGetContext(ctx context.Context, endpoint string, timeout time.Duration) ([]byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(reqCtx, "unix", dockerSocket)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := reqCtx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return nil, err
		}
	}
	stop := context.AfterFunc(reqCtx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer stop()
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.0\r\nHost: localhost\r\n\r\n", endpoint); err != nil {
		return nil, err
	}
	return readHTTPBody(conn)
}

// measurements turns one /stats response into the numbers this package reports.
//
// CPU is the share of the host's CPU time the container used between the two
// samples the runtime service took, scaled by the number of online CPUs so the figure is
// comparable to what `docker stats` prints. A zero system delta means the two
// samples are unusable, and no percentage is reported rather than an infinite
// one.
func measurements(payload apiStatsResponse) *ContainerStats {
	stats := &ContainerStats{}
	cpuDelta := payload.CPUStats.CPUUsage.TotalUsage - payload.PrecpuStats.CPUUsage.TotalUsage
	systemDelta := payload.CPUStats.SystemCPUUsage - payload.PrecpuStats.SystemCPUUsage
	online := payload.CPUStats.OnlineCPUs
	if online == 0 {
		online = 1
	}
	if systemDelta > 0 {
		stats.CPUPercent = float64(cpuDelta) / float64(systemDelta) * float64(online) * 100
	}
	stats.MemoryRSS = int64(payload.MemoryStats.Usage)
	stats.PIDs = payload.PidsStats.Current
	return stats
}

// readHTTPBody reads one HTTP response from conn and returns its body. The
// status line and headers are parsed rather than skipped so a non-200 answer is
// reported instead of being decoded as if it were the payload.
func readHTTPBody(conn net.Conn) ([]byte, error) {
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker API: %s", response.Status)
	}
	return io.ReadAll(response.Body)
}

// statsRowFormat is the `docker stats` template: one tab-separated row per
// container, which is the only shape this code parses.
const statsRowFormat = "{{.Name}}\t{{.CPUPerc}}\t{{.MemUsage}}\t{{.PIDs}}"

// inspectRowFormat is the `docker inspect` template for the two fields
// /stats does not carry.
const inspectRowFormat = "{{.Name}}\t{{.State.Status}}\t{{.State.StartedAt}}"

// allContainerStatsCLI samples every container through the `docker stats` CLI.
// It is the fallback for Windows and for hosts where the Engine socket is not
// reachable; the CLI does its own sampling, so one call covers them all.
func allContainerStatsCLIContext(ctx context.Context) map[string]*ContainerStats {
	table, err := dockerOutputContext(ctx, "stats", "--no-stream", "--format", statsRowFormat)
	if err != nil {
		return map[string]*ContainerStats{}
	}
	sampled := parseStatsTable(string(table))
	applyInspectContext(ctx, sampled)
	return sampled
}

// parseStatsTable reads the rows `docker stats` printed. A row that does not
// have all four columns is skipped rather than reported with zeroes.
func parseStatsTable(table string) map[string]*ContainerStats {
	sampled := make(map[string]*ContainerStats)
	rows := bufio.NewScanner(strings.NewReader(strings.TrimSpace(table)))
	for rows.Scan() {
		fields := strings.SplitN(rows.Text(), "\t", 4)
		if len(fields) < 4 {
			continue
		}
		sampled[strings.TrimSpace(fields[0])] = statsFromRow(fields[1], fields[2], fields[3])
	}
	return sampled
}

// statsFromRow turns the cpu, memory and pids columns into a sample. Each
// column is parsed on its own, so one unreadable value does not discard the
// others.
func statsFromRow(cpuColumn, memoryColumn, pidsColumn string) *ContainerStats {
	stats := &ContainerStats{}

	percent := strings.TrimSuffix(strings.TrimSpace(cpuColumn), "%")
	if percent, err := strconv.ParseFloat(percent, 64); err == nil {
		stats.CPUPercent = percent
	}
	// The memory column reads "357.7MiB / 7.66GiB": the first half is what the
	// container uses, the second is the limit.
	used, _, _ := strings.Cut(strings.TrimSpace(memoryColumn), " / ")
	stats.MemoryRSS = parseMemString(used)

	if pids, err := strconv.Atoi(strings.TrimSpace(pidsColumn)); err == nil {
		stats.PIDs = pids
	}
	return stats
}

// applyInspect fills in state and start time, which `docker stats` does not
// report. A failed inspect leaves the numbers alone rather than dropping the
// rows, so a container still shows its usage without its uptime.
func applyInspectContext(ctx context.Context, sampled map[string]*ContainerStats) {
	if len(sampled) == 0 || ctx.Err() != nil {
		return
	}
	names := make([]string, 0, len(sampled))
	for name := range sampled {
		names = append(names, name)
	}
	described, err := dockerOutputContext(ctx, append([]string{"inspect", "--format", inspectRowFormat}, names...)...)
	if err != nil {
		return
	}

	rows := bufio.NewScanner(strings.NewReader(strings.TrimSpace(string(described))))
	for rows.Scan() {
		fields := strings.SplitN(rows.Text(), "\t", 3)
		if len(fields) < 3 {
			continue
		}
		// inspect prints the name with its leading slash.
		name := strings.TrimPrefix(strings.TrimSpace(fields[0]), "/")
		if stats, listed := sampled[name]; listed {
			stats.State = fields[1]
			stats.Uptime = computeContainerUptime(fields[2])
		}
	}
}

// memoryUnits are the suffixes `docker stats` prints, largest first so a longer
// suffix is tested before the "B" it ends with.
var memoryUnits = []struct {
	suffix string
	scale  int64
}{
	{"GiB", 1 << 30},
	{"MiB", 1 << 20},
	{"KiB", 1 << 10},
	{"B", 1},
}

// parseMemString turns a memory string such as "357.7MiB" or "512KiB" into
// bytes. An unreadable value is zero.
func parseMemString(printed string) int64 {
	remaining := strings.TrimSpace(printed)
	for _, unit := range memoryUnits {
		digits, found := strings.CutSuffix(remaining, unit.suffix)
		if !found {
			continue
		}
		value, err := strconv.ParseFloat(strings.TrimSpace(digits), 64)
		if err != nil {
			return 0
		}
		return int64(value * float64(unit.scale))
	}
	return 0
}

// dockerStartTimeLayouts are the two shapes Docker prints StartedAt in: a
// UTC instant with nanoseconds, and the same with a numeric offset.
var dockerStartTimeLayouts = []string{
	"2006-01-02T15:04:05.999999999Z",
	"2006-01-02T15:04:05.999999999Z07:00",
}

// computeContainerUptime renders how long ago a container started, from the
// StartedAt Docker reports. An unparseable timestamp yields "" rather than a
// wrong age.
func computeContainerUptime(startedAt string) string {
	for _, layout := range dockerStartTimeLayouts {
		started, err := time.Parse(layout, startedAt)
		if err != nil {
			continue
		}
		return formatContainerDuration(time.Since(started))
	}
	return ""
}

// formatContainerDuration renders a container's age at the coarsest useful
// resolution: seconds, minutes, hours, then days.
func formatContainerDuration(age time.Duration) string {
	switch {
	case age < time.Minute:
		return fmt.Sprintf("%ds", int(age.Seconds()))
	case age < time.Hour:
		return fmt.Sprintf("%dm%ds", int(age.Minutes()), int(age.Seconds())%60)
	case age < 24*time.Hour:
		return fmt.Sprintf("%dh%dm", int(age.Hours()), int(age.Minutes())%60)
	default:
		return fmt.Sprintf("%dd%dh", int(age.Hours())/24, int(age.Hours())%24)
	}
}

// ObservedContainer is a read-only summary of one Docker container reported by
// `docker ps -a`, including its lifecycle state/status, Compose project labels,
// and published host ports.
type ObservedContainer struct {
	Name              string `json:"name"`
	Image             string `json:"image,omitempty"`
	State             string `json:"state,omitempty"`
	Status            string `json:"status,omitempty"`
	Ports             []int  `json:"ports,omitempty"`
	ComposeService    string `json:"compose_service,omitempty"`
	ComposeProject    string `json:"compose_project,omitempty"`
	ComposeWorkingDir string `json:"compose_working_dir,omitempty"`
}

// ListContainers returns all Docker containers (running, exited, restarting,
// etc.) observed via `docker ps -a`, bounded by ctx (or CLITimeout when ctx
// carries no deadline). A missing or unreachable Docker Engine returns an
// error rather than pretending zero containers exist.
func ListContainers(ctx context.Context) ([]ObservedContainer, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, CLITimeout)
		defer cancel()
	}
	listed, err := listAllContainersCtx(ctx)
	if err != nil {
		return nil, err
	}
	return toObservedContainers(listed), nil
}

func toObservedContainers(listed []container) []ObservedContainer {
	if len(listed) == 0 {
		return nil
	}
	out := make([]ObservedContainer, 0, len(listed))
	for _, c := range listed {
		seen := make(map[int]struct{}, len(c.portMappings))
		var hostPorts []int
		for _, m := range c.portMappings {
			if m.hostPort <= 0 {
				continue
			}
			if _, ok := seen[m.hostPort]; ok {
				continue
			}
			seen[m.hostPort] = struct{}{}
			hostPorts = append(hostPorts, m.hostPort)
		}
		out = append(out, ObservedContainer{
			Name:              strings.TrimPrefix(strings.TrimSpace(c.name), "/"),
			Image:             strings.TrimSpace(c.image),
			State:             strings.TrimSpace(c.state),
			Status:            strings.TrimSpace(c.status),
			Ports:             hostPorts,
			ComposeService:    strings.TrimSpace(c.composeService),
			ComposeProject:    strings.TrimSpace(c.composeProject),
			ComposeWorkingDir: strings.TrimSpace(c.composeWorkingDir),
		})
	}
	return out
}

// ContainerLogs reads the last tailLines of combined stdout/stderr for one
// Docker container via `docker logs --tail`, bounded by ctx (or CLITimeout
// when ctx has no deadline). It is strictly read-only.
func ContainerLogs(ctx context.Context, name string, tailLines int) ([]byte, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("container name is empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, CLITimeout)
		defer cancel()
	}
	if tailLines <= 0 {
		tailLines = 200
	}
	if tailLines > 2000 {
		tailLines = 2000
	}
	return dockerCommand(ctx, "logs", "--tail", strconv.Itoa(tailLines), name).CombinedOutput()
}

// StopContainer stops a container by name through `docker stop`.
func StopContainer(name string) error {
	stop, release := timedCommand("stop", name)
	defer release()
	if err := stop.Run(); err != nil {
		return fmt.Errorf("stopping container %s: %w", name, err)
	}
	return nil
}

// psFormat is the `docker ps --format` template parsePS reads: one
// tab-separated row per container, with compose labels and lifecycle state/status.
const psFormat = "{{.Names}}\t{{.Image}}\t{{.Ports}}" +
	"\t{{.Label \"com.docker.compose.service\"}}" +
	"\t{{.Label \"com.docker.compose.project\"}}" +
	"\t{{.Label \"com.docker.compose.project.working_dir\"}}" +
	"\t{{.State}}\t{{.Status}}"

// listContainers runs `docker ps` (running containers only) under CLITimeout.
// Port enrichment and stats sampling use this so exited containers are never
// polled for live stats or stamped onto active host listeners.
func listContainers() ([]container, error) {
	ctx, cancel := context.WithTimeout(context.Background(), CLITimeout)
	defer cancel()
	return listContainersCtx(ctx)
}

// listContainersCtx runs `docker ps` (running containers only) bound to ctx.
func listContainersCtx(ctx context.Context) ([]container, error) {
	printed, err := dockerCommand(ctx, "ps", "--format", psFormat).Output()
	if err != nil {
		return nil, err
	}
	return parsePS(printed), nil
}

// listAllContainersCtx runs `docker ps -a` bound to ctx so exited, crashed,
// and restarting containers are visible alongside running ones.
func listAllContainersCtx(ctx context.Context) ([]container, error) {
	printed, err := dockerCommand(ctx, "ps", "-a", "--format", psFormat).Output()
	if err != nil {
		return nil, err
	}
	return parsePS(printed), nil
}

// psMinColumns / psMaxColumns bound the tab-separated fields parsePS reads.
// Six columns is the legacy fixture shape (defaulting state to running);
// eight columns is what psFormat emits with State and Status.
const (
	psMinColumns = 6
	psMaxColumns = 8
)

// parsePS reads `docker ps --format psFormat` output. A row with fewer than
// psMinColumns fields is skipped: it is not a container this package can
// describe.
func parsePS(printed []byte) []container {
	var listed []container
	rows := bufio.NewScanner(strings.NewReader(string(printed)))
	for rows.Scan() {
		fields := strings.SplitN(rows.Text(), "\t", psMaxColumns)
		if len(fields) < psMinColumns {
			continue
		}
		state := "running"
		status := ""
		if len(fields) >= 7 {
			if s := strings.TrimSpace(fields[6]); s != "" {
				state = s
			}
		}
		if len(fields) >= 8 {
			status = strings.TrimSpace(fields[7])
		}
		listed = append(listed, container{
			name:              fields[0],
			image:             fields[1],
			portMappings:      parsePorts(fields[2]),
			composeService:    fields[3],
			composeProject:    fields[4],
			composeWorkingDir: fields[5],
			state:             state,
			status:            status,
		})
	}
	return listed
}

// parsePorts reads Docker's port list, where each entry reads
// "[host]:<hostPort>-><containerPort>/<proto>" and entries are comma-separated.
// Entries this package cannot use — no arrow, no host port — are dropped rather
// than guessed at.
func parsePorts(printed string) []portMapping {
	if printed == "" {
		return nil
	}
	var published []portMapping
	for _, entry := range strings.Split(printed, ",") {
		mapping, usable := parsePortEntry(strings.TrimSpace(entry))
		if usable {
			published = append(published, mapping)
		}
	}
	return published
}

// Docker prints both [::]:8080 and :::8080. Splitting at the last
// colon preserves the full address for listener attribution.
func parsePortEntry(entry string) (portMapping, bool) {
	host, target, found := strings.Cut(entry, "->")
	colon := strings.LastIndexByte(host, ':')
	if !found || colon <= 0 {
		return portMapping{}, false
	}
	addr := host[:colon]
	if strings.HasPrefix(addr, "[") && strings.HasSuffix(addr, "]") {
		addr = addr[1 : len(addr)-1]
	}
	ip, err := netip.ParseAddr(addr)
	if err != nil {
		return portMapping{}, false
	}
	published, err := strconv.ParseUint(host[colon+1:], 10, 16)
	if err != nil || published == 0 {
		return portMapping{}, false
	}
	port, proto, _ := strings.Cut(target, "/")
	dest, err := strconv.ParseUint(port, 10, 16)
	if err != nil || dest == 0 {
		return portMapping{}, false
	}
	return portMapping{address: ip, protocol: proto, hostPort: int(published), toPort: int(dest)}, true
}
