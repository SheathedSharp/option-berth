package claudehook

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
)

// ProjectSettings reports whether a worktree's .claude/settings.json enables
// oberth's hook command. It never reads settings.local.json, never inspects
// git history, and never writes a file.
type ProjectSettings struct {
	Path    string `json:"path,omitempty"`
	Present bool   `json:"settings_present"`
	Enabled bool   `json:"enabled"`
}

// DeliveryView is a redacted count of hook delivery leases for one worktree.
// It never includes pending findings, task text, or unknown reason strings.
type DeliveryView struct {
	Sessions   int    `json:"sessions"`
	Consumed   int    `json:"consumed"`
	Unconsumed int    `json:"unconsumed"`
	Active     int    `json:"active"`
	LastStatus string `json:"last_status,omitempty"`
	LastReason string `json:"last_reason,omitempty"`
}

// InspectProjectSettings looks only at <root>/.claude/settings.json.
func InspectProjectSettings(root string) (ProjectSettings, error) {
	return inspectHookFile(root, filepath.Join(".claude", "settings.json"), "claude-hook")
}

// InspectCodexProjectHooks looks only at <root>/.codex/hooks.json. Codex also
// reads a user-global hooks file; that one is never consulted here, because a
// project check must describe what this worktree itself commits.
func InspectCodexProjectHooks(root string) (ProjectSettings, error) {
	return inspectHookFile(root, filepath.Join(".codex", "hooks.json"), "codex-hook")
}

// inspectHookFile reads one committable hook file and reports whether it wires
// the named oberth hook command. It never reads a local/global override and
// never writes a file.
func inspectHookFile(root, relative, token string) (ProjectSettings, error) {
	root = filepath.Clean(strings.TrimSpace(root))
	if root == "" || root == "." {
		return ProjectSettings{}, nil
	}
	if !filepath.IsAbs(root) {
		abs, err := filepath.Abs(root)
		if err != nil {
			return ProjectSettings{}, err
		}
		root = abs
	}
	path := filepath.Join(root, relative)
	view := ProjectSettings{Path: path}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return view, nil
		}
		return view, err
	}
	view.Present = true
	var payload any
	if json.Unmarshal(data, &payload) != nil {
		return view, nil
	}
	view.Enabled = hooksEnableHook(payload, token)
	return view, nil
}

// hooksEnableHook looks only at hook command fields under the top-level hooks
// object. Incidental mentions, such as a permissions allow-list, are not
// opt-in. A command counts only when the hook name appears as its own argument
// token, not as a substring of a path or other word.
func hooksEnableHook(payload any, token string) bool {
	obj, ok := payload.(map[string]any)
	if !ok {
		return false
	}
	return hookCommandsInvoke(obj["hooks"], token)
}

func hookCommandsInvoke(value any, token string) bool {
	switch v := value.(type) {
	case map[string]any:
		if command, ok := v["command"].(string); ok && commandInvokesToken(command, token) {
			return true
		}
		for key, item := range v {
			if key == "command" {
				continue
			}
			if hookCommandsInvoke(item, token) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if hookCommandsInvoke(item, token) {
				return true
			}
		}
	}
	return false
}

func commandInvokesToken(command, token string) bool {
	for _, tok := range commandTokens(command) {
		if tok == token || filepath.Base(tok) == token {
			return true
		}
	}
	return false
}

func commandTokens(command string) []string {
	var tokens []string
	var b strings.Builder
	var quote rune
	flush := func() {
		if b.Len() == 0 {
			return
		}
		tokens = append(tokens, b.String())
		b.Reset()
	}
	for _, r := range command {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
				continue
			}
			b.WriteRune(r)
		case r == '\'' || r == '"':
			quote = r
		case unicode.IsSpace(r):
			flush()
		default:
			b.WriteRune(r)
		}
	}
	flush()
	return tokens
}

// nativeHookProviders is the set of per-host lease directories this package
// writes. Claude stays first: a session that only ever used Claude reads the
// same aggregate as before Codex hooks existed.
var nativeHookProviders = [...]string{"claude", "codex"}

// SummarizeDelivery is the Claude-only form of SummarizeDeliveryFor.
func SummarizeDelivery(home, worktreeID string) (DeliveryView, error) {
	return SummarizeDeliveryFor(home, "claude", worktreeID)
}

// SummarizeDeliveryFor lists lease.json files under one host's Attention hook
// directory that belong to worktreeID. Unknown keys, other worktrees, and lease
// bodies are ignored; Pending and Task are never copied into the view.
//
// LastStatus and LastReason come from the lease with the latest Expires.
// Lease files have no created-at field, so this is not necessarily the most
// recently started session when lease durations differ. Session counts still
// include every matching lease.
func SummarizeDeliveryFor(home, provider, worktreeID string) (DeliveryView, error) {
	view, _, err := summarizeProviderDelivery(home, provider, worktreeID)
	return view, err
}

// SummarizeAllDeliveries aggregates every native host's leases for one
// worktree, so a person who wires Codex instead of Claude still sees the
// sessions the hooks carried. The latest Expires across all hosts supplies
// LastStatus and LastReason, under the same limitation SummarizeDeliveryFor
// documents.
func SummarizeAllDeliveries(home, worktreeID string) (DeliveryView, error) {
	var merged DeliveryView
	var latest time.Time
	for _, provider := range nativeHookProviders {
		view, at, err := summarizeProviderDelivery(home, provider, worktreeID)
		if err != nil {
			return merged, err
		}
		merged.Sessions += view.Sessions
		merged.Consumed += view.Consumed
		merged.Unconsumed += view.Unconsumed
		merged.Active += view.Active
		if !at.IsZero() && (latest.IsZero() || at.After(latest)) {
			latest = at
			merged.LastStatus = view.LastStatus
			merged.LastReason = view.LastReason
		}
	}
	return merged, nil
}

func summarizeProviderDelivery(home, provider, worktreeID string) (DeliveryView, time.Time, error) {
	var view DeliveryView
	worktreeID = strings.TrimSpace(worktreeID)
	home = filepath.Clean(strings.TrimSpace(home))
	if worktreeID == "" || home == "" || !filepath.IsAbs(home) {
		return view, time.Time{}, nil
	}
	dir := filepath.Join(home, attn.AttentionDir, providerDirName(provider))
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return view, time.Time{}, nil
		}
		return view, time.Time{}, err
	}
	var latest time.Time
	for _, entry := range entries {
		if !entry.IsDir() || !validKey(entry.Name()) {
			continue
		}
		lease, err := readDeliveryLease(filepath.Join(dir, entry.Name(), "lease.json"))
		if err != nil || lease.WorktreeID != worktreeID {
			continue
		}
		view.Sessions++
		if lease.Consumed {
			view.Consumed++
		} else if !lease.Active || lease.Finished {
			view.Unconsumed++
		}
		if lease.Active {
			view.Active++
		}
		if latest.IsZero() || lease.Expires.After(latest) {
			latest = lease.Expires
			view.LastStatus = publicLeaseStatus(lease.Status)
			view.LastReason = publicLeaseReason(lease.Reason)
		}
	}
	return view, latest, nil
}

func readDeliveryLease(path string) (Lease, error) {
	var lease Lease
	f, err := os.Open(path)
	if err != nil {
		return lease, err
	}
	defer f.Close()
	err = json.NewDecoder(io.LimitReader(f, 64*1024)).Decode(&lease)
	lease.Pending = nil
	lease.Task = model.TaskContext{}
	return lease, err
}

// publicLeaseStatus is the redacted status a reader may see. "observing" is a
// lease that is attached and watching right now; dropping it would report an
// active session as "unavailable", which reads as a failure.
func publicLeaseStatus(status string) string {
	switch status {
	case "not_attached", "starting", "observing", "stopped", "unavailable":
		return status
	default:
		if status == "" {
			return ""
		}
		return "unavailable"
	}
}

func publicLeaseReason(reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return ""
	}
	base, suffix, cut := strings.Cut(reason, ":")
	switch base {
	case "lease_expired", "runtime_context_unavailable", "observer_stop_unconfirmed",
		"observer_start_failed", "observer_start_timeout", "observer_lost",
		"observer_cancelled_or_lost", "observer_failed", "pure_edit",
		"no_task_observation", "worktree_mismatch", "task_replaced",
		"invalid_observer_lease",
		"task_scoped", "task_stopped", "no_fresh_relevant_feedback",
		"feedback_stale_or_permission_changed", "already_delivered_mid_turn",
		"scope_required", "task_authorization_required", "readonly_task_authorization_required",
		"attention_permission_required", "disabled", "no_key":
		if !cut {
			return base
		}
		// Keep a known qualifier, but never echo an arbitrary suffix that
		// might be an RPC error.
		switch strings.TrimSpace(suffix) {
		case "runtime_service_required", "project_not_registered_in_runtime", "timeout":
			return base + ":" + strings.TrimSpace(suffix)
		default:
			return base
		}
	default:
		return "unavailable"
	}
}
