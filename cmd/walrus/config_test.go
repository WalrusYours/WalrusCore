package main

import (
	"testing"
	"time"
)

func fakeEnv(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func TestDefaultKeyIsLoopbackOnly(t *testing.T) {
	cfg, err := resolveListen(fakeEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AdminKey != "key" || !cfg.DevDefault || cfg.Addr != "127.0.0.1:8080" {
		t.Errorf("defaults = %+v", cfg)
	}
}

func TestDefaultKeyAllowsExplicitLoopback(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:9000", "localhost:9000", "[::1]:9000"} {
		if _, err := resolveListen(fakeEnv(map[string]string{"WALRUS_ADDR": addr})); err != nil {
			t.Errorf("%s should be allowed: %v", addr, err)
		}
	}
}

func TestDefaultKeyIsRefusedOnReachableAddresses(t *testing.T) {
	for _, addr := range []string{":8080", "0.0.0.0:8080", "192.168.1.5:8080", "example.com:8080", "[::]:8080"} {
		if _, err := resolveListen(fakeEnv(map[string]string{"WALRUS_ADDR": addr})); err == nil {
			t.Errorf("default key on %s should be refused", addr)
		}
	}
}

func TestTypingTheDefaultKeyExplicitlyIsTreatedTheSame(t *testing.T) {
	_, err := resolveListen(fakeEnv(map[string]string{"WALRUS_ADMIN_KEY": "key", "WALRUS_ADDR": ":8080"}))
	if err == nil {
		t.Error("WALRUS_ADMIN_KEY=key on a public address should be refused")
	}
}

func TestRealKeyListensEverywhereByDefault(t *testing.T) {
	cfg, err := resolveListen(fakeEnv(map[string]string{"WALRUS_ADMIN_KEY": "a-long-random-key"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AdminKey != "a-long-random-key" || cfg.DevDefault || cfg.Addr != ":8080" {
		t.Errorf("cfg = %+v", cfg)
	}
}

func TestRealKeyAllowsAnyAddress(t *testing.T) {
	cfg, err := resolveListen(fakeEnv(map[string]string{"WALRUS_ADMIN_KEY": "x1", "WALRUS_ADDR": "0.0.0.0:9000"}))
	if err != nil || cfg.Addr != "0.0.0.0:9000" {
		t.Errorf("cfg = %+v, err = %v", cfg, err)
	}
}

func TestTrainIntervalIsOffUnlessAsked(t *testing.T) {
	d, err := resolveTrainInterval(fakeEnv(nil))
	if err != nil || d != 0 {
		t.Errorf("unset = %v, %v; want 0 (train only on request)", d, err)
	}
	for in, want := range map[string]time.Duration{
		"15m": 15 * time.Minute, "1h": time.Hour, "1d": 24 * time.Hour, "1m": time.Minute, "0": 0,
	} {
		got, err := resolveTrainInterval(fakeEnv(map[string]string{"WALRUS_TRAIN_INTERVAL": in}))
		if err != nil || got != want {
			t.Errorf("%q = %v, %v; want %v", in, got, err, want)
		}
	}
}

func TestTrainIntervalRefusesNonsense(t *testing.T) {
	for _, in := range []string{"soon", "15", "-5m", "30s", "1ms"} {
		if d, err := resolveTrainInterval(fakeEnv(map[string]string{"WALRUS_TRAIN_INTERVAL": in})); err == nil {
			t.Errorf("%q was accepted as %v", in, d)
		}
	}
}

func TestTheDefaultDatabaseIsTheDevelopmentOneOnThisMachine(t *testing.T) {
	cfg, err := resolveStore(fakeEnv(nil))
	if err != nil || !cfg.Default || cfg.Memory || cfg.URI != "bolt://127.0.0.1:7687" || cfg.User != "neo4j" || cfg.Password != "walrus-dev-password" {
		t.Errorf("defaults = %+v, %v", cfg, err)
	}
	if cfg, err := resolveStore(fakeEnv(map[string]string{"NEO4J_URI": "memory"})); err != nil || !cfg.Memory {
		t.Errorf("memory = %+v, %v", cfg, err)
	}
}

func TestTheDevelopmentPasswordNeverLeavesThisMachine(t *testing.T) {
	for uri, local := range map[string]bool{
		"bolt://localhost:7687": true, "neo4j://127.0.0.1:9999": true, "bolt://[::1]:7687": true,
		"bolt://neo4j:7687": false, "neo4j+s://db.example.com": false, "bolt://10.0.0.5:7687": false, "://bad": false,
		"bolt://localhost.example.com:7687": false,
	} {
		cfg, err := resolveStore(fakeEnv(map[string]string{"NEO4J_URI": uri}))
		if (err == nil) != local {
			t.Errorf("%s without a password: %v", uri, err)
		}
		if !local && cfg.Password != "" {
			t.Errorf("%s was given the development password", uri)
		}
		if cfg, err := resolveStore(fakeEnv(map[string]string{"NEO4J_URI": uri, "NEO4J_PASSWORD": "p"})); err != nil || cfg.Password != "p" || cfg.Default {
			t.Errorf("%s with a password: %+v, %v", uri, cfg, err)
		}
	}
}
