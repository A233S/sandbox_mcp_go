package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

type Config struct {
	Port         int     `json:"port"`
	MCPPath      string  `json:"mcp_path"`
	DefaultImage string  `json:"default_image"`
	IdleHours    float64 `json:"idle_hours"`
	DataDir      string  `json:"data_dir"`
	BaseURL      string  `json:"base_url"`
	MaxOutputKB  int     `json:"max_output_kb"`
}

func (c *Config) IdleTimeout() time.Duration {
	return time.Duration(c.IdleHours * float64(time.Hour))
}

func loadConfig(path string) (*Config, error) {
	cfg := &Config{
		Port:         3800,
		MCPPath:      "/mcp",
		DefaultImage: "python:3.12-slim-bookworm",
		IdleHours:    72,
		DataDir:      "./data",
		MaxOutputKB:  16,
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return cfg, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if !strings.HasPrefix(cfg.MCPPath, "/") {
		cfg.MCPPath = "/" + cfg.MCPPath
	}
	if cfg.MaxOutputKB <= 0 {
		cfg.MaxOutputKB = 16
	}
	return cfg, nil
}
