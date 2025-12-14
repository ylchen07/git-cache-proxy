package config

import (
	"encoding/json"
	"fmt"
	"os"
	"time"
)

type Config struct {
	Server  ServerConfig `json:"server"`
	GitLab  GitLabConfig `json:"gitlab"`
	Cache   CacheConfig  `json:"cache"`
	Mirrors MirrorConfig `json:"mirrors"`
}

type ServerConfig struct {
	Host         string `json:"host"`
	Port         int    `json:"port"`
	ReadTimeout  string `json:"read_timeout"`
	WriteTimeout string `json:"write_timeout"`
}

type GitLabConfig struct {
	URL          string `json:"url"`
	ServiceToken string `json:"service_token"`
}

type CacheConfig struct {
	LFSPath   string `json:"lfs_path"`
	MaxSizeGB int    `json:"max_size_gb"`
	TTL       string `json:"ttl"`
}

type MirrorConfig struct {
	BasePath     string `json:"base_path"`
	SyncInterval string `json:"sync_interval"`
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config file: %w", err)
	}

	// Expand environment variables
	data = []byte(os.ExpandEnv(string(data)))

	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing config file: %w", err)
	}

	cfg.setDefaults()

	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("validating config: %w", err)
	}

	return &cfg, nil
}

func (c *Config) setDefaults() {
	if c.Server.Host == "" {
		c.Server.Host = "0.0.0.0"
	}
	if c.Server.Port == 0 {
		c.Server.Port = 8080
	}
	if c.Server.ReadTimeout == "" {
		c.Server.ReadTimeout = "30s"
	}
	if c.Server.WriteTimeout == "" {
		c.Server.WriteTimeout = "5m"
	}
	if c.Cache.LFSPath == "" {
		c.Cache.LFSPath = "/var/cache/git-cache-proxy/lfs"
	}
	if c.Cache.MaxSizeGB == 0 {
		c.Cache.MaxSizeGB = 50
	}
	if c.Cache.TTL == "" {
		c.Cache.TTL = "24h"
	}
	if c.Mirrors.BasePath == "" {
		c.Mirrors.BasePath = "/var/cache/git-cache-proxy/mirrors"
	}
	if c.Mirrors.SyncInterval == "" {
		c.Mirrors.SyncInterval = "5m"
	}
}

func (c *Config) validate() error {
	if c.GitLab.URL == "" {
		return fmt.Errorf("gitlab.url is required")
	}
	if c.GitLab.ServiceToken == "" {
		return fmt.Errorf("gitlab.service_token is required")
	}
	return nil
}

func (c *Config) ListenAddr() string {
	return fmt.Sprintf("%s:%d", c.Server.Host, c.Server.Port)
}

func (c *Config) GetReadTimeout() time.Duration {
	d, _ := time.ParseDuration(c.Server.ReadTimeout)
	if d == 0 {
		d = 30 * time.Second
	}
	return d
}

func (c *Config) GetWriteTimeout() time.Duration {
	d, _ := time.ParseDuration(c.Server.WriteTimeout)
	if d == 0 {
		d = 5 * time.Minute
	}
	return d
}

func (c *Config) GetSyncInterval() time.Duration {
	d, _ := time.ParseDuration(c.Mirrors.SyncInterval)
	if d == 0 {
		d = 5 * time.Minute
	}
	return d
}
