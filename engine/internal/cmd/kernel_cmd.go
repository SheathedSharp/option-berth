package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/kernel"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/spf13/cobra"
)

var (
	kernelProxyPort   int
	kernelNoProxy     bool
	kernelDetach      bool
	kernelIdleTimeout time.Duration
)

var kernelCmd = &cobra.Command{
	Use:     "kernel",
	Short:   "Manage the single-writer Berth Kernel (*.localhost proxy, Docker events, SSE hub)",
	GroupID: commandGroupOperations,
}

var kernelRunCmd = &cobra.Command{
	Use:   "run",
	Short: "Run the Berth Kernel in the foreground until signalled or idle-exited",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if kernelDetach {
			c := kernel.NewClient("")
			h, err := c.EnsureRunning(cmd.Context())
			if err != nil {
				return err
			}
			if flagJSON {
				return writeJSONTo(cmd.OutOrStdout(), h)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s Berth Kernel running detached (pid=%d, proxy=127.0.0.1:%d)\n",
				display.GlyphOK(), h.PID, h.ProxyPort)
			return nil
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		srv, err := kernel.Start(ctx, kernel.Options{
			ProxyPort:    kernelProxyPort,
			DisableProxy: kernelNoProxy,
			IdleTimeout:  kernelIdleTimeout,
		})
		if err != nil {
			return err
		}
		defer func() { _ = srv.Stop(context.Background()) }()
		if flagJSON {
			_ = writeJSONTo(cmd.OutOrStdout(), map[string]any{
				"ok":         true,
				"pid":        os.Getpid(),
				"socket":     srv.SocketPath(),
				"proxy_port": srv.ProxyPort(),
			})
		} else {
			fmt.Fprintf(cmd.OutOrStdout(), "%s Berth Kernel listening on %s (proxy 127.0.0.1:%d)\n",
				display.GlyphOK(), shortPath(srv.SocketPath()), srv.ProxyPort())
		}
		select {
		case <-ctx.Done():
			return srv.Stop(context.Background())
		case <-srv.Done():
			return nil
		}
	},
}

var kernelStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show Berth Kernel health, active proxy port, and live *.localhost routes",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		c := kernel.NewClient("")
		hCtx, cancel := context.WithTimeout(cmd.Context(), 1*time.Second)
		h, err := c.Health(hCtx)
		cancel()
		if err != nil || !h.OK {
			if flagJSON {
				_ = writeJSONTo(cmd.OutOrStdout(), map[string]any{
					"running": false,
					"socket":  paths.KernelSocket(),
				})
				return exitCodeError{code: 1}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s Berth Kernel is not running (%s)\n", display.Dim("○"), shortPath(paths.KernelSocket()))
			return exitCodeError{code: 1}
		}
		if flagJSON {
			return writeJSONTo(cmd.OutOrStdout(), map[string]any{
				"running":       true,
				"pid":           h.PID,
				"socket":        h.Socket,
				"proxy_port":    h.ProxyPort,
				"started_at":    h.StartedAt,
				"active_berths": h.ActiveBerths,
				"routes":        h.Routes,
			})
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s Berth Kernel running (pid=%d, proxy=127.0.0.1:%d, active_berths=%d, routes=%d)\n",
			display.GlyphOK(), h.PID, h.ProxyPort, h.ActiveBerths, len(h.Routes))
		for _, r := range h.Routes {
			fmt.Fprintf(cmd.OutOrStdout(), "  http://%s:%d → %s (%s)\n", r.Host, h.ProxyPort, r.Target, r.Node)
		}
		return nil
	},
}

var kernelStopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Gracefully stop the running Berth Kernel",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		c := kernel.NewClient("")
		if err := c.Shutdown(cmd.Context()); err != nil {
			if flagJSON {
				return writeJSONTo(cmd.OutOrStdout(), map[string]any{"stopped": false, "running": false})
			}
			fmt.Fprintln(cmd.OutOrStdout(), display.Dim("Berth Kernel is not running."))
			return nil
		}
		if flagJSON {
			return writeJSONTo(cmd.OutOrStdout(), map[string]any{"stopped": true})
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s Berth Kernel stopped.\n", display.GlyphOK())
		return nil
	},
}

var kernelPathCmd = &cobra.Command{
	Use:   "path",
	Short: "Print the local IPC socket path used by the Berth Kernel",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		sock := paths.KernelSocket()
		if flagJSON {
			return writeJSONTo(cmd.OutOrStdout(), map[string]any{"socket": sock})
		}
		fmt.Fprintln(cmd.OutOrStdout(), sock)
		return nil
	},
}

var kernelLogCmd = &cobra.Command{
	Use:   "log",
	Short: "Print the Berth Kernel log file path",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		p := paths.KernelLogPath()
		if flagJSON {
			return writeJSONTo(cmd.OutOrStdout(), map[string]any{"log": p})
		}
		fmt.Fprintln(cmd.OutOrStdout(), p)
		return nil
	},
}

func init() {
	kernelRunCmd.Flags().IntVar(&kernelProxyPort, "proxy-port", 0, "Preferred *.localhost reverse proxy port (default 17000 or BERTH_PROXY_PORT)")
	kernelRunCmd.Flags().BoolVar(&kernelNoProxy, "no-proxy", false, "Disable the *.localhost HTTP reverse proxy")
	kernelRunCmd.Flags().BoolVarP(&kernelDetach, "detach", "d", false, "Launch the Berth Kernel in the background and return once healthy")
	kernelRunCmd.Flags().DurationVar(&kernelIdleTimeout, "idle-timeout", kernel.DefaultIdleTimeout, "Auto-exit after this idle duration when 0 berths are active (<0 disables)")

	kernelCmd.AddCommand(kernelRunCmd, kernelStatusCmd, kernelStopCmd, kernelPathCmd, kernelLogCmd)
	rootCmd.AddCommand(kernelCmd)
}
