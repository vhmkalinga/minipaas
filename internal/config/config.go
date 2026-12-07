// Package config reads minipaas settings from the environment.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

type Config struct {
	Domain       string // apps live at <app>.<Domain>; the dashboard at Domain
	Token        string // admin token: dashboard login and git push password
	TLS          string // "acme", "internal" or "off"
	ACMEEmail    string
	DataDir      string
	WebDir       string // built React dashboard
	Listen       string
	SelfUpstream string // how Caddy reaches this process, e.g. minipaas:8080
	CaddyAdmin   string // Caddy admin API, e.g. http://caddy:2019
	CaddyOrigin  string // Host the admin API accepts, kept in every config we load
	Network      string // docker network shared by Caddy, minipaas and app containers
	DockerSocket string
	MaxBuilds    int
	BuildTimeout time.Duration
	KeepReleases int // images kept per app for rollbacks
	DrainPeriod  time.Duration
	AppMemoryMB  int     // memory limit per app container
	AppCPUs      float64 // CPU limit per app container
	HealthWait   time.Duration
}

func Load() (*Config, error) {
	c := &Config{
		Domain:       env("MINIPAAS_DOMAIN", "localhost"),
		Token:        os.Getenv("MINIPAAS_TOKEN"),
		TLS:          env("MINIPAAS_TLS", "off"),
		ACMEEmail:    os.Getenv("MINIPAAS_ACME_EMAIL"),
		DataDir:      env("MINIPAAS_DATA", "/data"),
		WebDir:       env("MINIPAAS_WEB_DIR", "/app/web"),
		Listen:       env("MINIPAAS_LISTEN", ":8080"),
		SelfUpstream: env("MINIPAAS_SELF_UPSTREAM", "minipaas:8080"),
		CaddyAdmin:   env("MINIPAAS_CADDY_ADMIN", "http://caddy:2019"),
		CaddyOrigin:  env("MINIPAAS_CADDY_ORIGIN", "caddy:2019"),
		Network:      env("MINIPAAS_NETWORK", "minipaas"),
		DockerSocket: env("MINIPAAS_DOCKER_SOCKET", "/var/run/docker.sock"),
		MaxBuilds:    envInt("MINIPAAS_MAX_BUILDS", 2),
		BuildTimeout: time.Duration(envInt("MINIPAAS_BUILD_TIMEOUT_MIN", 15)) * time.Minute,
		KeepReleases: envInt("MINIPAAS_KEEP_RELEASES", 5),
		DrainPeriod:  time.Duration(envInt("MINIPAAS_DRAIN_SECONDS", 5)) * time.Second,
		AppMemoryMB:  envInt("MINIPAAS_APP_MEMORY_MB", 512),
		AppCPUs:      float64(envInt("MINIPAAS_APP_CPU_MILLI", 1000)) / 1000,
		HealthWait:   time.Duration(envInt("MINIPAAS_HEALTH_TIMEOUT_SECONDS", 60)) * time.Second,
	}
	if len(c.Token) < 16 {
		return nil, fmt.Errorf("MINIPAAS_TOKEN must be set to at least 16 characters")
	}
	switch c.TLS {
	case "acme", "internal", "off":
	default:
		return nil, fmt.Errorf("MINIPAAS_TLS must be acme, internal or off, not %q", c.TLS)
	}
	if c.MaxBuilds < 1 {
		c.MaxBuilds = 1
	}
	if c.KeepReleases < 1 {
		c.KeepReleases = 1
	}
	abs, err := filepath.Abs(c.DataDir)
	if err != nil {
		return nil, err
	}
	c.DataDir = abs
	return c, nil
}

func (c *Config) ReposDir() string { return filepath.Join(c.DataDir, "repos") }
func (c *Config) LogsDir() string  { return filepath.Join(c.DataDir, "logs") }
func (c *Config) BuildDir() string { return filepath.Join(c.DataDir, "builds") }

// Scheme is the scheme public URLs use.
func (c *Config) Scheme() string {
	if c.TLS == "off" {
		return "http"
	}
	return "https"
}

func (c *Config) AppHost(app string) string { return app + "." + c.Domain }
func (c *Config) AppURL(app string) string  { return c.Scheme() + "://" + c.AppHost(app) }

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}
