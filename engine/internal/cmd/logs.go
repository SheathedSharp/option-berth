package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/berth"
	"github.com/sheathedsharp/option-berth/engine/internal/docker"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/spf13/cobra"
)

var (
	logsTail       int
	logsFirstError bool
)

var logsCmd = &cobra.Command{
	Use:     "logs <service>",
	Short:   "Read bounded logs for a berth's native node or Compose container",
	GroupID: commandGroupBerth,
	Args:    cobra.ExactArgs(1),
	RunE:    runLogs,
}

func init() {
	logsCmd.Flags().IntVarP(&logsTail, "tail", "n", 120, "Maximum trailing lines to return")
	logsCmd.Flags().BoolVar(&logsFirstError, "first-error", false, "Highlight and return the first error line if present")
	rootCmd.AddCommand(logsCmd)
}

func runLogs(cmd *cobra.Command, args []string) error {
	root, err := resolveWorktreeRoot("")
	if err != nil {
		return err
	}
	svc := strings.TrimSpace(args[0])
	st, err := senseViaKernelOrLocal(cmd.Context(), berth.SenseRequest{WorktreeRoot: root})
	if err != nil {
		return err
	}
	rec, _, _ := berth.LoadRecord(st.Worktree.ID)

	var text string
	var source string
	// 1. Check matching Compose container in current worktree.
	for _, n := range st.Nodes {
		if (n.Name == svc || n.Container == svc) && n.Container != "" {
			raw, dErr := docker.ContainerLogs(cmd.Context(), n.Container, logsTail)
			if dErr != nil {
				return dErr
			}
			text = string(raw)
			source = "container:" + n.Container
			break
		}
	}
	// 2. Fall back to supervised native run log file.
	if source == "" && rec != nil {
		for _, nr := range rec.NativeRuns {
			if nr.Name == svc && nr.LogPath != "" {
				raw, rErr := os.ReadFile(nr.LogPath)
				if rErr != nil {
					return rErr
				}
				if nr.LogOffset > 0 && int(nr.LogOffset) < len(raw) {
					raw = raw[nr.LogOffset:]
				}
				text = tailLines(string(raw), logsTail)
				source = "native:" + nr.LogPath
				break
			}
		}
	}
	if source == "" {
		return failHint("not_found", fmt.Sprintf("no live container or native log found for service %q in %s", svc, st.Worktree.Name), "run `oberth sense` to list active nodes")
	}

	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	firstErr := runtimecore.FindFirstErrorLine(lines)

	if flagJSON {
		return writeJSONTo(cmd.OutOrStdout(), map[string]any{
			"service":     svc,
			"source":      source,
			"first_error": firstErr,
			"output":      text,
		})
	}
	if logsFirstError && firstErr != "" {
		fmt.Fprintln(cmd.OutOrStdout(), firstErr)
		return nil
	}
	fmt.Fprint(cmd.OutOrStdout(), text)
	if !strings.HasSuffix(text, "\n") {
		fmt.Fprintln(cmd.OutOrStdout())
	}
	return nil
}

func tailLines(s string, max int) string {
	if max <= 0 {
		return s
	}
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	if len(lines) <= max {
		return s
	}
	return strings.Join(lines[len(lines)-max:], "\n")
}
