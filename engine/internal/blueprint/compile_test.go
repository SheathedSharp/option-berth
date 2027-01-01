package blueprint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

const native = `name: app
services:
  - name: api
    cwd: server
    cmd: ./run --port ${port}
    port: auto
    health: /ready
    prepare: ./build
    sources: []
    env:
      TOKEN: ${secret:APP_KEY}
      BRANCH: ${worktree}
  - name: web
    cmd: ./serve
    depends_on: [api]
    env: {BACKEND: "${api.url}"}
`

func TestCandidatePortableAndLateBound(t *testing.T) {
	root := t.TempDir()
	t.Setenv("APP_KEY", "do-not-copy")
	c, err := Compile(root, []byte(native))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c.Declaration, root) || strings.Contains(c.Declaration, "do-not-copy") || strings.Contains(c.Declaration, "app\"") {
		t.Fatal("candidate copied local facts")
	}
	for _, src := range []string{c.Declaration, strings.Replace(native, "name: app", "name: other", 1)} {
		d, err := Compile(t.TempDir(), []byte(src))
		if err != nil || c.Declaration != d.Declaration {
			t.Fatalf("unstable candidate: %v", err)
		}
		api := d.Config.Services[0]
		if !api.PortAuto || api.Sources == nil || len(api.Sources) != 0 || d.Config.Services[1].Env["BACKEND"] != "${api.url}" {
			t.Fatal("lost portable fields")
		}
	}
	if _, err := Secrets(c.Config.Services, nil); err == nil || !strings.Contains(err.Error(), "APP_KEY") {
		t.Fatalf("missing reference: %v", err)
	}
	value := "literal-${port}-do-not-copy"
	got, err := Secrets(c.Config.Services, map[string]string{"APP_KEY": value})
	if err != nil || got["api"]["TOKEN"] != value || c.Config.Services[0].Env["TOKEN"] != "${secret:APP_KEY}" {
		t.Fatalf("secret changed or persisted: %v", err)
	}
	if _, err := Secrets(c.Config.Services[1:], nil); err != nil {
		t.Fatal(err)
	}
	if names, err := os.ReadDir(root); err != nil || len(names) != 0 {
		t.Fatal("compilation wrote files")
	}
}

func TestCandidateUsesCheckoutEvenWithSpacesAndShadowFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "checkout with spaces")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	src := strings.TrimPrefix(native, "name: app\n")
	c, err := Compile(root, []byte(src))
	if err != nil || c.Config.Dir != groups.Canonical(root) {
		t.Fatalf("space in root: %v", err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "shadow"), filepath.Join(root, ".oberth-blueprint")); err != nil {
		t.Skip(err)
	}
	other, err := Compile(root, []byte(c.Declaration))
	if err != nil || other.Config.Dir != groups.Canonical(root) || other.Declaration != c.Declaration {
		t.Fatalf("local file changed projection: %v", err)
	}
}

func TestCandidateRefusesUnsafeFieldsWithoutEcho(t *testing.T) {
	for _, pair := range [][2]string{
		{"./run --port ${port}", "sh -c SENSITIVE"},
		{"./run --port ${port}", "./run --key=SENSITIVE"},
		{"./run --port ${port}", "./run SENSITIVE"},
		{"./build", "./build && SENSITIVE"},
		{"/ready", "{command: /tmp/SENSITIVE}"},
		{"/ready", "/ready?token=SENSITIVE"},
		{"server", "../SENSITIVE"},
		{"server", "C:/SENSITIVE"},
		{"sources: []", "sources: [/SENSITIVE]"},
		{"sources: []", "env_file: SENSITIVE"},
		{"sources: []", "unknown: SENSITIVE"},
		{"${secret:APP_KEY}", "SENSITIVE"},
		{"${api.url}", "https://user:SENSITIVE@db"},
		{"${api.url}", "${SENSITIVE.url}"},
		{"${port}", "${secret:SENSITIVE}"},
		{"name: app", "state: [{url: SENSITIVE}]"},
		{"name: app", "machine: [{name: SENSITIVE, port: 10}]"},
		{"name: app", "workspace: [{worktree: /SENSITIVE}]"},
		{"name: app", "name: [SENSITIVE"},
	} {
		_, err := Compile(t.TempDir(), []byte(strings.Replace(native, pair[0], pair[1], 1)))
		if err == nil || strings.Contains(err.Error(), "SENSITIVE") {
			t.Errorf("%s: %v", pair[0], err)
		}
	}
}
func TestScriptsRefuseMissingAndEscapingExecutables(t *testing.T) {
	root := t.TempDir()
	svc := groups.Service{Name: "api", Cmd: "./run"}
	if CheckScripts(root, []groups.Service{svc}) == nil {
		t.Fatal("accepted missing script")
	}
	outside := filepath.Join(t.TempDir(), "run")
	if err := os.WriteFile(outside, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "run")); err != nil {
		t.Skip(err)
	}
	if CheckScripts(root, []groups.Service{svc}) == nil {
		t.Fatal("followed script outside root")
	}
}
