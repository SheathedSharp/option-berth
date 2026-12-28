package cmd

import (
	"fmt"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/berth"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/spf13/cobra"
)

var (
	verifyURLs          []string
	verifyHTTPPath      string
	verifyCheckGitClean bool
	verifyCheckSiblings bool
	verifyTimeout       time.Duration
)

var verifyCmd = &cobra.Command{
	Use:     "verify",
	Short:   "Single-shot verification: HTTP/TCP probes, node error scan, git cleanliness, sibling check",
	GroupID: commandGroupBerth,
	Args:    cobra.NoArgs,
	RunE:    runVerify,
}

func init() {
	verifyCmd.Flags().StringSliceVar(&verifyURLs, "url", nil, "Explicit HTTP/TCP URLs to probe (default: auto-probe all listening berth nodes)")
	verifyCmd.Flags().StringVar(&verifyHTTPPath, "http-path", "/", "Path suffix for auto-derived HTTP probes")
	verifyCmd.Flags().BoolVar(&verifyCheckGitClean, "check-git-clean", false, "Fail if any Git-tracked file was dirtied")
	verifyCmd.Flags().BoolVar(&verifyCheckSiblings, "check-siblings", false, "Fail if any sibling berth container crashed")
	verifyCmd.Flags().DurationVar(&verifyTimeout, "timeout", 10*time.Second, "Per-verify timeout")
	rootCmd.AddCommand(verifyCmd)
}

func runVerify(cmd *cobra.Command, _ []string) error {
	root, err := resolveWorktreeRoot("")
	if err != nil {
		return err
	}
	rec, err := verifyViaKernelOrLocal(cmd.Context(), berth.VerifyRequest{
		WorktreeRoot:  root,
		URLs:          verifyURLs,
		HTTPPath:      verifyHTTPPath,
		CheckGitClean: verifyCheckGitClean,
		CheckSiblings: verifyCheckSiblings,
		Timeout:       verifyTimeout,
	})
	if err != nil {
		return err
	}
	if flagJSON {
		_ = writeJSONTo(cmd.OutOrStdout(), rec)
		if !rec.OK {
			return exitCodeError{code: 1}
		}
		return nil
	}
	out := cmd.OutOrStdout()
	glyph := display.GlyphOK()
	if !rec.OK {
		glyph = display.Red("✗")
	}
	fmt.Fprintf(out, "%s %s\n", glyph, rec.Summary)
	for _, p := range rec.Probes {
		st := display.Green("OK")
		if !p.OK {
			st = display.Red("FAIL")
		}
		fmt.Fprintf(out, "  %s %-36s (%dms) %s\n", st, p.Target, p.LatencyMs, p.Error)
	}
	for svc, msg := range rec.NodeErrors {
		fmt.Fprintf(out, "  %s node %s: %s\n", display.Red("ERR"), svc, msg)
	}
	for _, f := range rec.GitDirtyTracked {
		fmt.Fprintf(out, "  %s dirty tracked: %s\n", display.Yellow("GIT"), f)
	}
	for _, a := range rec.SiblingAlerts {
		fmt.Fprintf(out, "  %s %s\n", display.Red("SIBLING"), a)
	}
	if !rec.OK {
		return exitCodeError{code: 1}
	}
	return nil
}
