package docker

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// ComposeConfigTimeout bounds `docker compose config --format json`.
const ComposeConfigTimeout = 15 * time.Second

// ComposeOpTimeout bounds `docker compose up/down` when caller sets no deadline.
const ComposeOpTimeout = 180 * time.Second

// ContainerExitInfo holds exact exit and OOM metadata from `docker inspect`.
type ContainerExitInfo struct {
	Status     string `json:"status"`
	ExitCode   int    `json:"exit_code"`
	OOMKilled  bool   `json:"oom_killed"`
	Health     string `json:"health,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`
	FinishedAt string `json:"finished_at,omitempty"`
}

// EngineEvent is one parsed container lifecycle event from `docker events`.
type EngineEvent struct {
	Action         string `json:"action"`
	ContainerID    string `json:"container_id"`
	ContainerName  string `json:"container_name"`
	Image          string `json:"image,omitempty"`
	ComposeService string `json:"compose_service,omitempty"`
	ComposeProject string `json:"compose_project,omitempty"`
	WorkingDir     string `json:"working_dir,omitempty"`
	ExitCode       string `json:"exit_code,omitempty"`
	TimeNano       int64  `json:"time_nano,omitempty"`
}

// ComposeConfigJSON runs read-only `docker compose -f <file> --project-directory <dir> config --format json`
// so anchors, profiles, .env files, and relative paths are resolved by Docker Compose itself.
func ComposeConfigJSON(ctx context.Context, projectDir, composeFile string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, ComposeConfigTimeout)
		defer cancel()
	}
	absFile := composeFile
	if !filepath.IsAbs(absFile) {
		absFile = filepath.Join(projectDir, composeFile)
	}
	cmd := dockerCommand(ctx, "compose", "-f", absFile, "--project-directory", projectDir, "config", "--format", "json")
	cmd.Dir = projectDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("docker compose config failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// ComposeUp starts an isolated Compose project using a resolved compose file
// outside the repository while keeping --project-directory anchored at projectDir.
func ComposeUp(ctx context.Context, project, projectDir, composeFile string, services []string, build bool) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, ComposeOpTimeout)
		defer cancel()
	}
	args := []string{"compose", "-p", project, "--project-directory", projectDir, "-f", composeFile, "up", "-d", "--remove-orphans"}
	if build {
		args = append(args, "--build")
	}
	args = append(args, services...)
	cmd := dockerCommand(ctx, args...)
	cmd.Dir = projectDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("docker compose up (%s): %w: %s", project, err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// ComposeDown tears down ONLY the named isolated Compose project.
func ComposeDown(ctx context.Context, project, projectDir, composeFile string, removeVolumes bool) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
	}
	args := []string{"compose", "-p", project}
	if strings.TrimSpace(projectDir) != "" {
		args = append(args, "--project-directory", projectDir)
	}
	if strings.TrimSpace(composeFile) != "" {
		args = append(args, "-f", composeFile)
	}
	args = append(args, "down", "--remove-orphans")
	if removeVolumes {
		args = append(args, "-v")
	}
	cmd := dockerCommand(ctx, args...)
	if strings.TrimSpace(projectDir) != "" {
		cmd.Dir = projectDir
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("docker compose down (%s): %w: %s", project, err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// InspectContainerState reads exact lifecycle, exit code, OOMKilled, and health
// status for one container.
func InspectContainerState(ctx context.Context, name string) (ContainerExitInfo, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return ContainerExitInfo{}, fmt.Errorf("container name is empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, CLITimeout)
		defer cancel()
	}
	const tmpl = `{"status":{{json .State.Status}},"exit_code":{{.State.ExitCode}},"oom_killed":{{.State.OOMKilled}},"started_at":{{json .State.StartedAt}},"finished_at":{{json .State.FinishedAt}}{{if .State.Health}},"health":{{json .State.Health.Status}}{{end}}}`
	out, err := dockerCommand(ctx, "inspect", "--format", tmpl, name).Output()
	if err != nil {
		return ContainerExitInfo{}, err
	}
	var info ContainerExitInfo
	if err := json.Unmarshal(out, &info); err != nil {
		return ContainerExitInfo{}, fmt.Errorf("decode docker inspect for %s: %w", name, err)
	}
	return info, nil
}

// StreamEvents streams real-time container lifecycle events via
// `docker events --filter type=container --format {{json .}}` until ctx is
// cancelled or the stream closes.
func StreamEvents(ctx context.Context, onEvent func(EngineEvent)) error {
	if ctx == nil {
		return fmt.Errorf("nil context")
	}
	cmd := dockerCommand(ctx, "events", "--filter", "type=container", "--format", "{{json .}}")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() { _ = cmd.Wait() }()

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 16<<10), 256<<10)
	for sc.Scan() {
		if ev, ok := ParseEngineEvent(sc.Bytes()); ok && onEvent != nil {
			onEvent(ev)
		}
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil {
		return err
	}
	return ctx.Err()
}

// ParseEngineEvent decodes one line of `docker events --format '{{json .}}'`.
func ParseEngineEvent(raw []byte) (EngineEvent, bool) {
	var wire struct {
		Action   string `json:"Action"`
		Status   string `json:"status"`
		ID       string `json:"id"`
		TimeNano int64  `json:"timeNano"`
		Actor    struct {
			ID         string            `json:"ID"`
			Attributes map[string]string `json:"Attributes"`
		} `json:"Actor"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return EngineEvent{}, false
	}
	action := strings.TrimSpace(wire.Action)
	if action == "" {
		action = strings.TrimSpace(wire.Status)
	}
	if action == "" {
		return EngineEvent{}, false
	}
	id := strings.TrimSpace(wire.Actor.ID)
	if id == "" {
		id = strings.TrimSpace(wire.ID)
	}
	attrs := wire.Actor.Attributes
	return EngineEvent{
		Action:         action,
		ContainerID:    id,
		ContainerName:  strings.TrimSpace(attrs["name"]),
		Image:          strings.TrimSpace(attrs["image"]),
		ComposeService: strings.TrimSpace(attrs["com.docker.compose.service"]),
		ComposeProject: strings.TrimSpace(attrs["com.docker.compose.project"]),
		WorkingDir:     strings.TrimSpace(attrs["com.docker.compose.project.working_dir"]),
		ExitCode:       strings.TrimSpace(attrs["exitCode"]),
		TimeNano:       wire.TimeNano,
	}, true
}
