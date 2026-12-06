package doctor

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestIsWrapperForExecutable(t *testing.T) {
	goos := runtime.GOOS
	root := t.TempDir()
	real := filepath.Join(root, "real", "oberth")
	mustMkdir(t, filepath.Dir(real), 0o755)
	if err := os.WriteFile(real, []byte("fake\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	wrapperPath := func(name, body string) string {
		p := filepath.Join(root, name)
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("shell exec quotes the running binary", func(t *testing.T) {
		wrap := wrapperPath("sh-wrap", "#!/bin/sh\nexec \""+real+"\" \"$@\"\n")
		if !isWrapperForExecutable(goos, wrap, real) {
			t.Fatal("expected shell wrapper to match")
		}
	})

	t.Run("python real variable names the running binary", func(t *testing.T) {
		wrap := wrapperPath("py-wrap", "#!/usr/bin/env python3\nreal = \""+real+"\"\nos.execv(real, [real] + sys.argv[1:])\n")
		if !isWrapperForExecutable(goos, wrap, real) {
			t.Fatal("expected python wrapper to match")
		}
	})

	t.Run("canonical running path matches wrapper", func(t *testing.T) {
		link := filepath.Join(root, "oberth-link")
		if err := os.Symlink(real, link); err != nil {
			t.Skip("symlink not available:", err)
		}
		canon := canonicalPath(link)
		wrap := wrapperPath("via-link", "#!/bin/sh\nexec '"+canon+"'\n")
		if !isWrapperForExecutable(goos, wrap, link, canon) {
			t.Fatal("expected wrapper to match canonical candidate")
		}
	})

	t.Run("prefix collision does not match", func(t *testing.T) {
		other := real + "2"
		wrap := wrapperPath("collision", "#!/bin/sh\nexec "+other+"\n")
		if isWrapperForExecutable(goos, wrap, real) {
			t.Fatal("path prefix collision must not match")
		}
	})

	t.Run("wrapper to a different binary does not match", func(t *testing.T) {
		other := filepath.Join(root, "other-bin")
		if err := os.WriteFile(other, []byte("x\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		wrap := wrapperPath("other-wrap", "#!/bin/sh\nexec "+other+"\n")
		if isWrapperForExecutable(goos, wrap, real) {
			t.Fatal("wrapper to another binary must not match")
		}
	})

	t.Run("comment-only mention does not match", func(t *testing.T) {
		wrap := wrapperPath("comment", "#!/bin/sh\n# forwards to "+real+"\nexec /usr/bin/false\n")
		if isWrapperForExecutable(goos, wrap, real) {
			t.Fatal("comment-only path must not match")
		}
	})

	t.Run("compiled binary is not a wrapper", func(t *testing.T) {
		if isWrapperForExecutable(goos, real, real) {
			t.Fatal("non-script binary must not match")
		}
	})

	t.Run("oversized file is not inspected", func(t *testing.T) {
		huge := wrapperPath("huge", "#!/bin/sh\n"+strings.Repeat("x", maxWrapperInspect)+"\nexec "+real+"\n")
		if isWrapperForExecutable(goos, huge, real) {
			t.Fatal("oversized script must not match")
		}
	})
}

func TestCLIOnPathWrapperIntegration(t *testing.T) {
	goos := runtime.GOOS
	t.Run("PATH shim that execs the running binary is ok", func(t *testing.T) {
		env := fakeEnv(t)
		root := t.TempDir()
		real := write(t, filepath.Join(root, "libexec", "oberth"), "#!/bin/sh\necho real\n")
		wrap := write(t, filepath.Join(root, "bin", "oberth"), "#!/bin/sh\nexec '"+real+"'\n")
		mustChmod(t, real, 0o755)
		mustChmod(t, wrap, 0o755)

		env.Executable = func() (string, error) { return real, nil }
		env.LookPath = func(string) (string, error) { return wrap, nil }
		env.GOOS = goos

		wantStatus(t, run(t, env, checkCLIOnPath), StatusOK)
	})

	t.Run("wrapper only mentions running in a comment still warns", func(t *testing.T) {
		env := fakeEnv(t)
		root := t.TempDir()
		real := write(t, filepath.Join(root, "real", "oberth"), "#!/bin/sh\n")
		wrap := write(t, filepath.Join(root, "wrap", "oberth"), "#!/bin/sh\n# use "+real+"\nexec /bin/false\n")
		env.Executable = func() (string, error) { return real, nil }
		env.LookPath = func(string) (string, error) { return wrap, nil }
		wantStatus(t, run(t, env, checkCLIOnPath), StatusWarn)
	})

	t.Run("compiled PATH wrapper argv0 matches PATH resolution", func(t *testing.T) {
		env := fakeEnv(t)
		root := t.TempDir()
		real := write(t, filepath.Join(root, "libexec", "oberth"), "\x7fELF-real-binary\n")
		wrap := write(t, filepath.Join(root, "bin", "oberth"), "\x7fELF-wrapper-binary\n")
		mustChmod(t, real, 0o755)
		mustChmod(t, wrap, 0o711)

		env.Executable = func() (string, error) { return real, nil }
		env.LookPath = func(string) (string, error) { return wrap, nil }
		env.Argv0 = wrap
		wantStatus(t, run(t, env, checkCLIOnPath), StatusOK)
	})

	t.Run("non-executable file matching argv0 still warns", func(t *testing.T) {
		env := fakeEnv(t)
		root := t.TempDir()
		real := write(t, filepath.Join(root, "libexec", "oberth"), "\x7fELF-real-binary\n")
		wrap := write(t, filepath.Join(root, "bin", "oberth"), "\x7fELF-not-exec\n")
		mustChmod(t, real, 0o755)
		mustChmod(t, wrap, 0o644)

		env.Executable = func() (string, error) { return real, nil }
		env.LookPath = func(string) (string, error) { return wrap, nil }
		env.Argv0 = wrap
		wantStatus(t, run(t, env, checkCLIOnPath), StatusWarn)
	})

	t.Run("argv0 is real binary while PATH names wrapper warns", func(t *testing.T) {
		env := fakeEnv(t)
		root := t.TempDir()
		real := write(t, filepath.Join(root, "libexec", "oberth"), "fake\n")
		wrap := write(t, filepath.Join(root, "bin", "oberth"), "wrapper\n")
		mustChmod(t, real, 0o711)
		mustChmod(t, wrap, 0o711)

		env.Executable = func() (string, error) { return real, nil }
		env.LookPath = func(string) (string, error) { return wrap, nil }
		env.Argv0 = real
		wantStatus(t, run(t, env, checkCLIOnPath), StatusWarn)
	})

	t.Run("relative argv0 warns", func(t *testing.T) {
		env := fakeEnv(t)
		root := t.TempDir()
		real := write(t, filepath.Join(root, "oberth"), "fake\n")
		wrap := write(t, filepath.Join(root, "wrap", "oberth"), "other\n")
		env.Executable = func() (string, error) { return real, nil }
		env.LookPath = func(string) (string, error) { return wrap, nil }
		env.Argv0 = "oberth"
		wantStatus(t, run(t, env, checkCLIOnPath), StatusWarn)
	})
}
