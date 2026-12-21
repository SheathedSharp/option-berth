//go:build darwin || linux

package display

import (
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const osc11Timeout = 50 * time.Millisecond

func stdoutIsTerminal() bool { return isTermiosFD(int(os.Stdout.Fd())) }
func stdinIsTerminal() bool  { return isTermiosFD(int(os.Stdin.Fd())) }

func isTermiosFD(fd int) bool {
	_, err := unix.IoctlGetTermios(fd, ioctlReadTermios)
	return err == nil
}

// skipOSC11Probe returns true in environments where an OSC 11 round-trip is
// unsafe or prone to delayed replies leaking into the next shell prompt (SSH
// connections with high RTT, or terminal multiplexers that swallow/defer OSC).
func skipOSC11Probe(getenv func(string) string) bool {
	for _, key := range []string{"SSH_CONNECTION", "SSH_TTY", "SSH_CLIENT", "TMUX", "STY"} {
		if strings.TrimSpace(getenv(key)) != "" {
			return true
		}
	}
	return false
}

// probeTerminalBackground queries the controlling terminal for its actual
// background RGB via OSC 11 followed immediately by a DA1 sentinel (`\x1b[c`).
//
// Why the DA1 sentinel matters (a well-known terminal engineering lesson from
// termenv/lipgloss/notcurses):
//   - Terminals that support OSC 11 reply with `\x1b]11;rgb:...` followed by
//     `\x1b[?...c` in ~1–2ms.
//   - Terminals that ignore OSC 11 (such as older Apple Terminal.app) still
//     answer DA1 (`\x1b[?...c`) in ~1ms, letting us exit immediately instead of
//     stalling for the full timeout or leaving unread escape bytes in the shell
//     input buffer.
func probeTerminalBackground() Theme {
	if skipOSC11Probe(os.Getenv) {
		return ThemeUnknown
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return ThemeUnknown
	}
	defer tty.Close()

	fd := int(tty.Fd())
	orig, err := unix.IoctlGetTermios(fd, ioctlReadTermios)
	if err != nil {
		return ThemeUnknown
	}
	raw := *orig
	raw.Lflag &^= unix.ECHO | unix.ICANON | unix.ISIG
	raw.Iflag &^= unix.ICRNL
	raw.Cc[unix.VMIN] = 0
	raw.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(fd, ioctlWriteTermios, &raw); err != nil {
		return ThemeUnknown
	}
	defer func() { _ = unix.IoctlSetTermios(fd, ioctlWriteTermios, orig) }()

	// Query OSC 11 (background color) + DA1 (primary device attributes sentinel).
	if _, err := tty.Write([]byte("\x1b]11;?\x07\x1b[c")); err != nil {
		return ThemeUnknown
	}

	deadline := time.Now().Add(osc11Timeout)
	var buf strings.Builder
	chunk := make([]byte, 64)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		ms := int(remaining.Milliseconds())
		if ms < 1 {
			ms = 1
		}
		pfd := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, pollErr := unix.Poll(pfd, ms)
		if pollErr != nil || n <= 0 || (pfd[0].Revents&unix.POLLIN) == 0 {
			break
		}
		rn, readErr := tty.Read(chunk)
		if rn > 0 {
			buf.Write(chunk[:rn])
			s := buf.String()
			// Stop once DA1 reply (`\x1b[?...c`) has arrived so no unread
			// sentinel bytes remain in the tty input queue.
			if hasDA1Terminator(s) || buf.Len() >= 256 {
				break
			}
		}
		if readErr != nil {
			break
		}
	}
	return parseOSC11Response(buf.String())
}

// hasDA1Terminator reports whether s contains a complete CSI Primary Device
// Attributes reply (`\x1b[?...c`).
func hasDA1Terminator(s string) bool {
	idx := strings.Index(s, "\x1b[?")
	if idx < 0 {
		return false
	}
	return strings.IndexByte(s[idx+3:], 'c') >= 0
}
