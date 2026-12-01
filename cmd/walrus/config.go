package main

import (
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/timurcravtov/walrus/internal/schema"
	"github.com/timurcravtov/walrus/internal/store/neo4j"
)

const devAdminKey = "key"

type listenConfig struct {
	AdminKey   string
	Addr       string
	DevDefault bool
}

// resolveListen picks the admin key and listen address from the environment. Without
// WALRUS_ADMIN_KEY it falls back to the development key and loopback only; that key is
// never allowed on an address other machines can reach.
func resolveListen(getenv func(string) string) (listenConfig, error) {
	key := getenv("WALRUS_ADMIN_KEY")
	addr := getenv("WALRUS_ADDR")
	cfg := listenConfig{AdminKey: key, Addr: addr}

	if key == "" {
		cfg.AdminKey = devAdminKey
		if addr == "" {
			cfg.Addr = "127.0.0.1:8080"
		}
	} else if addr == "" {
		cfg.Addr = ":8080"
	}
	cfg.DevDefault = cfg.AdminKey == devAdminKey

	if cfg.DevDefault && !isLoopback(cfg.Addr) {
		return cfg, fmt.Errorf("the default admin key %q may only be used on a loopback address, but WALRUS_ADDR is %q: set WALRUS_ADMIN_KEY", devAdminKey, cfg.Addr)
	}
	return cfg, nil
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// minTrainInterval keeps a typo from retraining the models in a loop.
const minTrainInterval = time.Minute

// resolveTrainInterval reads WALRUS_TRAIN_INTERVAL, how often the engine retrains its learned models
// (a schema duration such as 15m or 1d). Unset or 0 means only when asked, with POST /v1/models/train.
func resolveTrainInterval(getenv func(string) string) (time.Duration, error) {
	raw := getenv("WALRUS_TRAIN_INTERVAL")
	if raw == "0" {
		return 0, nil
	}
	d, err := schema.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("WALRUS_TRAIN_INTERVAL: %w", err)
	}
	if d != 0 && d.Std() < minTrainInterval {
		return 0, fmt.Errorf("WALRUS_TRAIN_INTERVAL is %q; use %s or more, or leave it unset to train only on request", raw, minTrainInterval)
	}
	return d.Std(), nil
}

// The development database, as the compose file creates it by default.
const (
	devNeo4jURI      = "bolt://127.0.0.1:7687"
	devNeo4jPassword = "walrus-dev-password"
	memoryURI        = "memory"
)

type storeConfig struct {
	neo4j.Config
	Memory  bool          // NEO4J_URI=memory: keep nothing
	Default bool          // nothing was set: the development database on this machine
	Wait    time.Duration // how long to wait for the database to come up
}

// resolveStore reads where the data is kept. With nothing set it is the development database on this
// machine. The development password is public, so it is only ever sent to this machine: a database
// anywhere else needs NEO4J_PASSWORD.
func resolveStore(getenv func(string) string) (storeConfig, error) {
	cfg := storeConfig{
		Config: neo4j.Config{URI: getenv("NEO4J_URI"), User: getenv("NEO4J_USER"), Password: getenv("NEO4J_PASSWORD"), Namespace: getenv("WALRUS_NAMESPACE")},
		Wait:   2 * time.Minute,
	}
	if cfg.URI == memoryURI {
		cfg.Memory = true
		return cfg, nil
	}
	if cfg.URI == "" {
		cfg.URI, cfg.Default, cfg.Wait = devNeo4jURI, true, time.Minute
	}
	if cfg.User == "" {
		cfg.User = "neo4j"
	}
	if cfg.Password == "" {
		u, err := url.Parse(cfg.URI)
		if err != nil || !isLoopback(net.JoinHostPort(u.Hostname(), "0")) {
			return cfg, fmt.Errorf("NEO4J_PASSWORD is required for %s: the development password is only used for a database on this machine", cfg.URI)
		}
		cfg.Password = devNeo4jPassword
	}
	return cfg, nil
}
