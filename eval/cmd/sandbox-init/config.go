package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

type sandboxConfig struct {
	StageTmp string   `json:"stage_tmp"`
	WorkRoot string   `json:"work_root"`
	BinSrc   string   `json:"bin_src"`
	BinDst   string   `json:"bin_dst"`
	SockSrc  string   `json:"sock_src"`
	IpcDir   string   `json:"ipc_dir"`
	RoDirs   []string `json:"ro_dirs"`
	RoFiles  []string `json:"ro_files"`
}

func parseSandboxConfigLine(line string) (sandboxConfig, error) {
	line = strings.TrimSpace(line)
	if line == "" {
		return sandboxConfig{}, errors.New("empty config line")
	}
	var cfg sandboxConfig
	if err := json.Unmarshal([]byte(line), &cfg); err != nil {
		return sandboxConfig{}, err
	}
	return cfg, validateSandboxConfig(cfg)
}

func validateSandboxConfig(cfg sandboxConfig) error {
	if strings.TrimSpace(cfg.StageTmp) == "" {
		return errors.New("stage_tmp required")
	}
	if strings.TrimSpace(cfg.WorkRoot) == "" {
		return errors.New("work_root required")
	}
	if strings.TrimSpace(cfg.BinSrc) == "" {
		return errors.New("bin_src required")
	}
	if strings.TrimSpace(cfg.BinDst) == "" {
		return errors.New("bin_dst required")
	}
	if strings.TrimSpace(cfg.IpcDir) == "" {
		return errors.New("ipc_dir required")
	}
	tmpRoot := filepath.Clean("/tmp")
	stage := filepath.Clean(cfg.StageTmp)
	if strings.HasPrefix(stage, tmpRoot+string(filepath.Separator)) || stage == tmpRoot {
		return fmt.Errorf("stage_tmp must not live under /tmp: %s", cfg.StageTmp)
	}
	return nil
}
