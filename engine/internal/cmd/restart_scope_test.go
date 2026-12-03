package cmd

import (
	"errors"
	"strings"
	"testing"
)

func TestRestartBareRefusesMultiServiceManifestBeforeRuntime(t *testing.T) {
	dir := t.TempDir()
	cfg := writeManifest(t, dir, `name: shop
services:
  - name: api
    cmd: echo api
    port: 3000
  - name: worker
    cmd: echo worker
`)
	t.Chdir(dir)
	withRestartFlags(t, nil)
	noRuntimeServiceReachable(t)

	err := restartRun(restartTestCommand(), nil)
	var ce *cliErr
	if !errors.As(err, &ce) || ce.Code != "invalid_params" {
		t.Fatalf("err = %v, want invalid_params before runtime dial", err)
	}
	if !strings.Contains(ce.Msg, "declares 2 services") {
		t.Fatalf("message = %q, want scope refusal", ce.Msg)
	}
	if !strings.Contains(ce.Hint, "api") || !strings.Contains(ce.Hint, "worker") {
		t.Fatalf("hint = %q, want declared service names", ce.Hint)
	}
	if !strings.Contains(ce.Hint, "--only") || !strings.Contains(ce.Hint, "--all") {
		t.Fatalf("hint = %q, want --only and --all examples", ce.Hint)
	}
	_ = cfg
}

func TestRestartRejectsAllWithOnly(t *testing.T) {
	withRestartFlags(t, []string{"api"})
	restartAll = true

	err := restartRun(restartTestCommand(), nil)
	var usage usageError
	if !errors.As(err, &usage) {
		t.Fatalf("err = %v, want usageError", err)
	}
	if !strings.Contains(err.Error(), "--all and --only") {
		t.Fatalf("err = %v, want combination named", err)
	}
}

func TestRestartRejectsAllWithRun(t *testing.T) {
	withRestartFlags(t, nil)
	restartAll = true
	restartRunFlag = "some-run"

	err := restartRun(restartTestCommand(), nil)
	var usage usageError
	if !errors.As(err, &usage) {
		t.Fatalf("err = %v, want usageError", err)
	}
	if !strings.Contains(err.Error(), "--all and --run") {
		t.Fatalf("err = %v, want combination named", err)
	}
}

func TestRestartBareAllowsSingleServiceManifest(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `name: solo
services:
  - name: api
    cmd: echo api
    port: 3000
`)
	t.Chdir(dir)
	withRestartFlags(t, nil)
	noRuntimeServiceReachable(t)

	err := restartRun(restartTestCommand(), nil)
	var ce *cliErr
	if errors.As(err, &ce) && ce.Code == "invalid_params" {
		t.Fatalf("single-service bare restart was rejected by multi-service guard: %v", err)
	}
}