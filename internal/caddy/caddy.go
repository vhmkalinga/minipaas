// Package caddy renders the whole routing table as Caddy JSON config and
// loads it through Caddy's admin API.
//
// Loading a full config is atomic and graceful in Caddy: new connections
// see the new routes, in-flight requests finish on the old ones. That is the
// switch at the heart of a zero-downtime deploy.
package caddy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Route sends one host to one upstream (host:port on the docker network).
type Route struct {
	Host     string
	Upstream string
}

type Router struct {
	AdminURL    string
	AdminOrigin string
	Dashboard   Route
	TLS         string // acme | internal | off
	ACMEEmail   string
	mu          sync.Mutex
	hc          *http.Client
}

func New(adminURL, adminOrigin string, dashboard Route, tls, email string) *Router {
	return &Router{
		AdminURL: adminURL, AdminOrigin: adminOrigin, Dashboard: dashboard,
		TLS: tls, ACMEEmail: email,
		hc: &http.Client{Timeout: 30 * time.Second},
	}
}

type obj = map[string]any

func proxy(upstream string) obj {
	return obj{
		"handler":   "reverse_proxy",
		"upstreams": []obj{{"dial": upstream}},
		// -1 flushes immediately: needed for SSE log streams and git's sideband.
		"flush_interval": -1,
	}
}

func hostRoute(r Route) obj {
	return obj{
		"match":    []obj{{"host": []string{r.Host}}},
		"handle":   []obj{proxy(r.Upstream)},
		"terminal": true,
	}
}

// Config builds the Caddy config for the dashboard plus apps.
func (r *Router) Config(apps []Route) obj {
	routes := []obj{hostRoute(r.Dashboard)}
	hosts := []string{r.Dashboard.Host}
	for _, a := range apps {
		routes = append(routes, hostRoute(a))
		hosts = append(hosts, a.Host)
	}
	routes = append(routes, obj{
		"handle": []obj{{
			"handler":     "static_response",
			"status_code": strconv.Itoa(http.StatusNotFound),
			"body":        "No app is deployed at this address.\n",
		}},
	})

	server := obj{"routes": routes}
	cfg := obj{
		// Re-sent with every load: a config without it would move the admin
		// API back to localhost and lock minipaas out.
		"admin": obj{"listen": "0.0.0.0:2019", "origins": []string{r.AdminOrigin}},
	}
	switch r.TLS {
	case "off":
		server["listen"] = []string{":80"}
		server["automatic_https"] = obj{"disable": true}
	case "internal":
		server["listen"] = []string{":443"} // Caddy adds the :80 → https redirect itself
		cfg["apps"] = obj{"tls": obj{"automation": obj{"policies": []obj{{
			"subjects": hosts,
			"issuers":  []obj{{"module": "internal"}},
		}}}}}
	case "acme":
		server["listen"] = []string{":443"} // Caddy adds the :80 → https redirect itself
		issuer := obj{"module": "acme"}
		if r.ACMEEmail != "" {
			issuer["email"] = r.ACMEEmail
		}
		cfg["apps"] = obj{"tls": obj{"automation": obj{"policies": []obj{{
			"subjects": hosts,
			"issuers":  []obj{issuer},
		}}}}}
	}
	appsCfg, _ := cfg["apps"].(obj)
	if appsCfg == nil {
		appsCfg = obj{}
		cfg["apps"] = appsCfg
	}
	appsCfg["http"] = obj{"servers": obj{"minipaas": server}}
	return cfg
}

// Load replaces Caddy's running config. Calls are serialised so two deploys
// finishing together cannot load their configs out of order.
func (r *Router) Load(ctx context.Context, apps []Route) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, err := json.Marshal(r.Config(apps))
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.AdminURL+"/load", bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.hc.Do(req)
	if err != nil {
		return fmt.Errorf("caddy load: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("caddy load: %s: %s", resp.Status, bytes.TrimSpace(msg))
	}
	return nil
}
