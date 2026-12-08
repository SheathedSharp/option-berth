//go:build linux

package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const prSetName = 15

func main() {
	if inChildInit() {
		runChildInit()
		return
	}
	runParent()
}

func inChildInit() bool {
	return os.Getpid() == 1
}

func runParent() {
	stdinReader := bufio.NewReader(os.Stdin)
	cfgLine, err := readStdinConfigLine(stdinReader)
	if err != nil {
		fail(err)
	}
	cfgR, cfgW, err := os.Pipe()
	if err != nil {
		fail(err)
	}
	stR, stW, err := os.Pipe()
	if err != nil {
		fail(err)
	}
	aliveR, aliveW, err := os.Pipe()
	if err != nil {
		fail(err)
	}
	self, err := os.Executable()
	if err != nil {
		fail(err)
	}
	// Pass argv[0]="init" with no extra arguments so /proc/1/cmdline in the
	// child PID namespace is literally "init\x00" and leaks no harness paths.
	cmd := &exec.Cmd{
		Path:   self,
		Args:   []string{"init"},
		Stderr: os.Stderr,
		SysProcAttr: &syscall.SysProcAttr{
			Cloneflags: syscall.CLONE_NEWPID | syscall.CLONE_NEWNS,
		},
		ExtraFiles: []*os.File{cfgR, stW, aliveR},
	}
	if err := cmd.Start(); err != nil {
		fail(err)
	}
	childPID := cmd.Process.Pid
	_ = cfgR.Close()
	_ = stW.Close()
	_ = aliveR.Close()

	if _, err := cfgW.Write([]byte(cfgLine)); err != nil {
		killAndWait(cmd)
		fail(err)
	}
	_ = cfgW.Close()

	statusLine, err := bufio.NewReader(stR).ReadString('\n')
	_ = stR.Close()
	if err != nil {
		killAndWait(cmd)
		fail(err)
	}
	if statusLine != "ok\n" {
		killAndWait(cmd)
		fmt.Fprintf(os.Stderr, "init setup failed: %q\n", statusLine)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stdout, "ready %d\n", childPID)
	_ = os.Stdout.Sync()

	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	var closeAlive sync.Once
	dropChild := func(sig os.Signal) {
		closeAlive.Do(func() {
			_ = aliveW.Close()
		})
		if sig != nil {
			_ = cmd.Process.Signal(sig)
		}
	}

	stdinClosed := make(chan struct{})
	go func() {
		defer close(stdinClosed)
		for {
			_, readErr := stdinReader.ReadByte()
			if readErr != nil {
				return
			}
		}
	}()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	for {
		select {
		case sig := <-sigCh:
			dropChild(sig)
		case <-stdinClosed:
			stdinClosed = nil
			dropChild(syscall.SIGTERM)
		case <-waitCh:
			closeAlive.Do(func() {
				_ = aliveW.Close()
			})
			if cmd.ProcessState != nil {
				if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok {
					if ws.Signaled() {
						os.Exit(128 + int(ws.Signal()))
					}
					os.Exit(ws.ExitStatus())
				}
				os.Exit(cmd.ProcessState.ExitCode())
			}
			os.Exit(0)
		}
	}
}

func readStdinConfigLine(reader *bufio.Reader) (string, error) {
	line, err := reader.ReadString('\n')
	if err != nil && err != io.EOF {
		return "", err
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return "", fmt.Errorf("missing config line on stdin")
	}
	if _, err := parseSandboxConfigLine(line); err != nil {
		return "", err
	}
	return line + "\n", nil
}

func runChildInit() {
	setProcessName("init")
	cfgFile := os.NewFile(3, "config")
	statusFile := os.NewFile(4, "status")
	aliveFile := os.NewFile(5, "parent-alive")
	if cfgFile == nil || statusFile == nil || aliveFile == nil {
		os.Exit(1)
	}
	cfgBytes, err := io.ReadAll(cfgFile)
	_ = cfgFile.Close()
	if err != nil {
		fmt.Fprintf(os.Stderr, "read config: %v\n", err)
		os.Exit(1)
	}
	cfg, err := parseSandboxConfigLine(strings.TrimSpace(string(cfgBytes)))
	if err != nil {
		fmt.Fprintf(os.Stderr, "parse config: %v\n", err)
		os.Exit(1)
	}
	syscall.Umask(0o022)
	if err := performMounts(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "%s\n", err)
		os.Exit(1)
	}
	if _, err := statusFile.WriteString("ok\n"); err != nil {
		os.Exit(1)
	}
	_ = statusFile.Close()

	null, err := os.OpenFile("/dev/null", os.O_RDWR, 0)
	if err != nil {
		os.Exit(1)
	}
	nullFD := int(null.Fd())
	for _, targetFD := range []int{0, 1, 2} {
		if nullFD != targetFD {
			_ = syscall.Dup3(nullFD, targetFD, 0)
		}
	}
	if nullFD > 2 {
		_ = null.Close()
	}

	sigCh := make(chan os.Signal, 16)
	signal.Notify(sigCh, syscall.SIGCHLD, syscall.SIGTERM, syscall.SIGINT)

	aliveClosed := make(chan struct{})
	go func() {
		defer close(aliveClosed)
		buf := make([]byte, 1)
		for {
			_, readErr := aliveFile.Read(buf)
			if readErr != nil {
				return
			}
		}
	}()

	reap := func() {
		for {
			var ws syscall.WaitStatus
			pid, waitErr := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
			if pid <= 0 || waitErr != nil {
				break
			}
		}
	}

	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-aliveClosed:
			os.Exit(0)
		case sig := <-sigCh:
			switch sig {
			case syscall.SIGCHLD:
				reap()
			case syscall.SIGTERM, syscall.SIGINT:
				os.Exit(0)
			}
		case <-ticker.C:
			reap()
		}
	}
}

func performMounts(cfg sandboxConfig) error {
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		if err := runMount("--make-rprivate", "/"); err != nil {
			return fmt.Errorf("make-rprivate: %w", err)
		}
	}
	if err := syscall.Mount("proc", "/proc", "proc", 0, ""); err != nil {
		if err := runMount("-t", "proc", "proc", "/proc"); err != nil {
			return fmt.Errorf("proc mount: %w", err)
		}
	}
	stagePath := filepath.Clean(cfg.StageTmp)
	if err := os.MkdirAll(stagePath, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(stagePath, 0o700)
	if err := syscall.Mount("tmpfs", stagePath, "tmpfs", 0, "mode=1777,size=2g"); err != nil {
		if err := runMount("-t", "tmpfs", "-o", "mode=1777,size=2g", "tmpfs", stagePath); err != nil {
			return fmt.Errorf("stage tmpfs: %w", err)
		}
	}
	workRoot := resolvePath(cfg.WorkRoot)
	tmpRoot := resolvePath("/tmp")
	if underPath(workRoot, tmpRoot) && workRoot != tmpRoot {
		rel, err := filepath.Rel(tmpRoot, workRoot)
		if err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			cur := stagePath
			parts := strings.Split(rel, string(filepath.Separator))
			for _, part := range parts[:len(parts)-1] {
				if part == "" {
					continue
				}
				cur = filepath.Join(cur, part)
				if err := os.Mkdir(cur, 0o755); err != nil && !os.IsExist(err) {
					return err
				}
				_ = os.Chmod(cur, 0o755)
			}
			bindTarget := filepath.Join(stagePath, rel)
			if err := os.MkdirAll(bindTarget, 0o755); err != nil {
				return err
			}
			if err := bindMount(cfg.WorkRoot, bindTarget); err != nil {
				return fmt.Errorf("work_root bind: %w", err)
			}
		}
	}
	if err := moveMount(stagePath, "/tmp"); err != nil {
		return fmt.Errorf("tmp move: %w", err)
	}
	if err := os.MkdirAll(cfg.BinDst, 0o755); err != nil {
		return err
	}
	if err := bindMount(cfg.BinSrc, cfg.BinDst); err != nil {
		return fmt.Errorf("bin bind: %w", err)
	}
	if err := remountReadOnly(cfg.BinDst); err != nil {
		return fmt.Errorf("bin ro: %w", err)
	}
	if strings.TrimSpace(cfg.SockSrc) != "" {
		if err := os.MkdirAll(cfg.IpcDir, 0o711); err != nil {
			return err
		}
		if err := syscall.Mount("tmpfs", cfg.IpcDir, "tmpfs", 0, "mode=0711,size=4m"); err != nil {
			if err := runMount("-t", "tmpfs", "-o", "mode=0711,size=4m", "tmpfs", cfg.IpcDir); err != nil {
				return fmt.Errorf("ipc tmpfs: %w", err)
			}
		}
		sockNode := filepath.Join(cfg.IpcDir, "s")
		f, err := os.OpenFile(sockNode, os.O_CREATE|os.O_RDWR, 0o666)
		if err != nil {
			return err
		}
		_ = f.Close()
		_ = os.Chmod(sockNode, 0o666)
		if err := bindMount(cfg.SockSrc, sockNode); err != nil {
			return fmt.Errorf("sock bind: %w", err)
		}
	}
	for _, d := range cfg.RoDirs {
		p := filepath.Clean(d)
		info, err := os.Stat(p)
		if err != nil || !info.IsDir() {
			continue
		}
		if err := syscall.Mount("tmpfs", p, "tmpfs", syscall.MS_RDONLY, "mode=0555,size=4k"); err != nil {
			_ = runMount("-t", "tmpfs", "-o", "ro,mode=0555,size=4k", "tmpfs", p)
		}
	}
	for _, f := range cfg.RoFiles {
		p := filepath.Clean(f)
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			continue
		}
		_ = bindMount("/dev/null", p)
	}
	return nil
}

func resolvePath(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return filepath.Clean(resolved)
}

func underPath(child, parent string) bool {
	child = filepath.Clean(child)
	parent = filepath.Clean(parent)
	if child == parent {
		return true
	}
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func runMount(args ...string) error {
	cmd := exec.Command("mount", args...)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run()
}

func bindMount(src, dst string) error {
	if err := syscall.Mount(src, dst, "", syscall.MS_BIND, ""); err != nil {
		return runMount("--bind", src, dst)
	}
	return nil
}

func remountReadOnly(target string) error {
	flags := uintptr(syscall.MS_BIND | syscall.MS_REMOUNT | syscall.MS_RDONLY)
	if err := syscall.Mount("", target, "", flags, ""); err != nil {
		return runMount("-o", "remount,ro,bind", target)
	}
	return nil
}

func moveMount(src, dst string) error {
	if err := syscall.Mount(src, dst, "", syscall.MS_MOVE, ""); err != nil {
		return runMount("--move", src, dst)
	}
	return nil
}

func setProcessName(name string) {
	b := []byte(name + "\x00")
	_, _, _ = syscall.Syscall(syscall.SYS_PRCTL, prSetName, uintptr(unsafe.Pointer(&b[0])), 0)
	runtime.KeepAlive(b)
}

func killAndWait(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Signal(syscall.SIGKILL)
	}
	_ = cmd.Wait()
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
