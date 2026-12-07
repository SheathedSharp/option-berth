package main

import (
	"strings"
	"testing"
)

func TestParseSandboxConfig(t *testing.T) {
	line := `{"stage_tmp":"/var/stage","work_root":"/tmp/ws","bin_src":"/h/shims","bin_dst":"/usr/local/libexec/bin","sock_src":"/h/s","ipc_dir":"/run/local-ipc","ro_dirs":["/secret"],"ro_files":[]}` + "\n"
	cfg, err := parseSandboxConfigLine(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StageTmp != "/var/stage" || cfg.BinSrc != "/h/shims" {
		t.Fatalf("unexpected %+v", cfg)
	}
}

func TestValidateSandboxConfigRejectsStageUnderTmp(t *testing.T) {
	_, err := parseSandboxConfigLine(`{"stage_tmp":"/tmp/stage","work_root":"/tmp/ws","bin_src":"/a","bin_dst":"/b","ipc_dir":"/run/ipc"}`)
	if err == nil {
		t.Fatal("expected stage_tmp under /tmp to fail")
	}
}

func TestValidateSandboxConfigRequiresFields(t *testing.T) {
	_, err := parseSandboxConfigLine(`{"stage_tmp":"/var/stage"}`)
	if err == nil {
		t.Fatal("expected missing fields to fail")
	}
}
