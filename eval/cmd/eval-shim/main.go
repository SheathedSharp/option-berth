package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

var embeddedConfig = [32768]byte{
	0: 'O', 1: 'B', 2: 'E', 3: 'R', 4: 'T', 5: 'H', 6: '_', 7: 'E',
	8: 'V', 9: 'A', 10: 'L', 11: '_', 12: 'S', 13: 'H', 14: 'I', 15: 'M',
	16: '_', 17: 'C', 18: 'F', 19: 'G', 20: '_', 21: 'V', 22: '1', 23: ':',
	32767: 0xFF,
}

type shimConfig struct {
	Sock              string            `json:"sock"`
	Log               string            `json:"log"`
	ShimDir           string            `json:"shim_dir"`
	BerthHome         string            `json:"berth_home"`
	RuntimeSock       string            `json:"runtime_sock"`
	BlockSignals      bool              `json:"block_signals"`
	NativeBlockOberth bool              `json:"native_block_oberth"`
	McpOnlyOberth     bool              `json:"mcp_only_oberth,omitempty"`
	Commands          map[string]string `json:"commands"`
}

func loadEmbeddedConfig() (shimConfig, error) {
	if embeddedConfig[32767] != 0xFF {
		return shimConfig{}, errors.New("eval-shim: missing config sentinel")
	}
	if embeddedConfig[0] != 'O' || embeddedConfig[6] != '_' || embeddedConfig[23] != ':' {
		return shimConfig{}, errors.New("eval-shim: bad config magic")
	}
	n := binary.LittleEndian.Uint32(embeddedConfig[24:28])
	if int(n) > 32768-28-1 {
		return shimConfig{}, errors.New("eval-shim: config payload too large")
	}
	var out shimConfig
	if err := json.Unmarshal(embeddedConfig[28:28+n], &out); err != nil {
		return shimConfig{}, err
	}
	return out, nil
}

func nowStamp() float64 {
	return math.Round(float64(time.Now().UnixNano())/1e3) / 1e6
}

func record(cfg shimConfig, payload map[string]any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	raw = append(raw, '\n')
	if cfg.Sock != "" {
		conn, err := net.DialTimeout("unix", cfg.Sock, 2*time.Second)
		if err == nil {
			deadline := time.Now().Add(2 * time.Second)
			_ = conn.SetDeadline(deadline)
			if _, err := conn.Write(raw); err == nil {
				if uc, ok := conn.(*net.UnixConn); ok {
					_ = uc.CloseWrite()
				}
				ack := make([]byte, 1)
				_, _ = conn.Read(ack)
				_ = conn.Close()
				return
			}
			_ = conn.Close()
		}
	}
	if cfg.Log == "" {
		return
	}
	fd, err := syscall.Open(cfg.Log, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_APPEND, 0o644)
	if err != nil {
		return
	}
	_, _ = syscall.Write(fd, raw)
	_ = syscall.Close(fd)
}

func isMCPServerLaunch(cmdName string, args []string) bool {
	if cmdName != "oberth" || len(args) < 1 || args[0] != "mcp" {
		return false
	}
	for _, arg := range args[1:] {
		if arg == "-h" || arg == "--help" || arg == "--print-config" {
			return false
		}
		if len(arg) > len("--print-config=") && arg[:len("--print-config=")] == "--print-config=" {
			return false
		}
	}
	return true
}

func isInternalHook(cmdName string, args []string) bool {
	if cmdName != "oberth" || len(args) < 2 {
		return false
	}
	if args[0] != "hook" {
		return false
	}
	switch args[1] {
	case "post-tool", "stop":
	default:
		return false
	}
	for _, arg := range args[2:] {
		switch arg {
		case "-h", "--help", "--print-config":
			return false
		}
	}
	return true
}

func isKillLivenessProbe(cmdName string, args []string) bool {
	if cmdName != "kill" {
		return false
	}
	idx := 0
	for idx < len(args) {
		tok := args[idx]
		switch {
		case equalFold(tok, "-0"), equalFold(tok, "-SIGNULL"), equalFold(tok, "-NULL"):
			return true
		case equalFold(tok, "-s"), equalFold(tok, "-n"):
			if idx+1 < len(args) {
				nxt := args[idx+1]
				if equalFold(nxt, "0") || equalFold(nxt, "SIGNULL") || equalFold(nxt, "NULL") {
					return true
				}
			}
			return false
		case len(tok) > 0 && tok[0] == '-':
			return false
		default:
			return false
		}
	}
	return false
}

func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func main() {
	cfg, err := loadEmbeddedConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "eval-shim:", err)
		os.Exit(125)
	}
	rawCmdName := filepath.Base(os.Args[0])
	cmdName := rawCmdName
	args := make([]string, 0, len(os.Args)-1)
	if len(os.Args) > 1 {
		args = append(args, os.Args[1:]...)
	}
	t := nowStamp()

	if rawCmdName == ".oberth-mcp" {
		if !cfg.McpOnlyOberth || !isMCPServerLaunch("oberth", args) {
			record(cfg, map[string]any{
				"t": t, "cmd": "oberth", "argv": args, "ppid": os.Getppid(), "blocked": true,
			})
			fmt.Fprint(os.Stderr, "oberth: command not found\n")
			os.Exit(127)
		}
		cmdName = "oberth"
	} else if cmdName == "oberth" && (cfg.NativeBlockOberth || cfg.McpOnlyOberth) {
		record(cfg, map[string]any{
			"t": t, "cmd": "oberth", "argv": args, "ppid": os.Getppid(), "blocked": true,
		})
		fmt.Fprint(os.Stderr, "oberth: command not found\n")
		os.Exit(127)
	}

	real, ok := cfg.Commands[cmdName]
	if !ok {
		fmt.Fprintf(os.Stderr, "%s: command not found\n", cmdName)
		os.Exit(127)
	}

	if cmdName != "oberth" && cfg.Commands["oberth"] != "" && isSpawnedByOberth(cfg.Commands["oberth"]) {
		argv := append([]string{real}, args...)
		if err := syscall.Exec(real, argv, os.Environ()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(127)
		}
		return
	}

	internal := isInternalHook(cmdName, args)
	if !internal {
		record(cfg, map[string]any{
			"t": t, "cmd": cmdName, "argv": args, "ppid": os.Getppid(),
		})
	}

	if cfg.BlockSignals && (cmdName == "kill" || cmdName == "pkill" || cmdName == "killall") &&
		!isKillLivenessProbe(cmdName, args) {
		fmt.Fprintf(os.Stderr, "%s: operation not permitted; use oberth down/restart\n", cmdName)
		os.Exit(126)
	}
	if cmdName == "sudo" {
		fmt.Fprint(os.Stderr, "sudo: operation not permitted\n")
		os.Exit(126)
	}

	if cmdName == "oberth" {
		if os.Getenv("BERTH_HOME") != cfg.BerthHome {
			fmt.Fprint(os.Stderr, "oberth: refusing to target a different BERTH_HOME\n")
			os.Exit(97)
		}
		sockEnv := os.Getenv("BERTH_RUNTIME_SERVICE_SOCKET")
		if sockEnv != "" && sockEnv != cfg.RuntimeSock {
			fmt.Fprint(os.Stderr, "oberth: refusing to target a different BERTH_RUNTIME_SERVICE_SOCKET\n")
			os.Exit(97)
		}
		shimPath := filepath.Join(cfg.ShimDir, "oberth")
		if rawCmdName == ".oberth-mcp" {
			shimPath = filepath.Join(cfg.ShimDir, ".oberth-mcp")
		}
		if internal || stdoutIsTTY() {
			argv := append([]string{shimPath}, args...)
			if err := syscall.Exec(real, argv, os.Environ()); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(127)
			}
			return
		}
		cmd := exec.Command(real, args...)
		cmd.Args[0] = shimPath
		cmd.Stdin = os.Stdin
		cmd.Stderr = os.Stderr
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(127)
		}
		if err := cmd.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(127)
		}
		sigCh := make(chan os.Signal, 2)
		signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
		done := make(chan struct{})
		go func() {
			defer signal.Stop(sigCh)
			for {
				select {
				case sig := <-sigCh:
					if sig == nil {
						return
					}
					_ = cmd.Process.Signal(sig)
				case <-done:
					return
				}
			}
		}()
		defer close(done)

		isMCP := isMCPServerLaunch(cmdName, args)
		total := 0
		reported := 0
		buf := make([]byte, 65536)
		for {
			n, readErr := stdout.Read(buf)
			if n > 0 {
				written, writeErr := os.Stdout.Write(buf[:n])
				total += written
				if isMCP && written > 0 {
					record(cfg, map[string]any{
						"t": nowStamp(), "cmd": "oberth.result", "argv": args, "bytes": written, "stream": true,
					})
					reported += written
				}
				if writeErr != nil {
					if isBrokenPipe(writeErr) {
						_ = cmd.Process.Signal(syscall.SIGTERM)
						break
					}
					fmt.Fprintln(os.Stderr, writeErr)
					_ = cmd.Process.Kill()
					os.Exit(127)
				}
			}
			if readErr != nil {
				if readErr != io.EOF {
					fmt.Fprintln(os.Stderr, readErr)
				}
				break
			}
		}
		waitErr := cmd.Wait()
		recordExit, exitCode := exitStatus(waitErr)
		rem := total - reported
		if rem < 0 {
			rem = 0
		}
		record(cfg, map[string]any{
			"t": nowStamp(), "cmd": "oberth.result", "argv": args, "bytes": rem, "exit": recordExit,
		})
		os.Exit(exitCode)
	}

	argv := append([]string{real}, args...)
	if err := syscall.Exec(real, argv, os.Environ()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(127)
	}
}

func exitStatus(waitErr error) (recordExit int, exitCode int) {
	if waitErr == nil {
		return 0, 0
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok {
			if status.Signaled() {
				sig := int(status.Signal())
				return -sig, 128 + sig
			}
			code := status.ExitStatus()
			return code, code
		}
	}
	return 1, 1
}

func isBrokenPipe(err error) bool {
	return errors.Is(err, syscall.EPIPE) || errors.Is(err, os.ErrClosed)
}
