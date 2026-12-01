// Command walrus is the WALRUS recommendation server.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/timurcravtov/walrus/internal/api"
	"github.com/timurcravtov/walrus/internal/learn"
	"github.com/timurcravtov/walrus/internal/rank"
	"github.com/timurcravtov/walrus/internal/schema"
	"github.com/timurcravtov/walrus/internal/store"
	"github.com/timurcravtov/walrus/internal/store/memory"
	"github.com/timurcravtov/walrus/internal/store/neo4j"
)

// version is stamped at release time: -ldflags "-X main.version=1.2.3". It must stay a var for -X to work.
var version = "0.0.0-dev"

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// newInstanceID is offered to the store, which keeps the first one it is given.
func newInstanceID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// openStore connects to Neo4j when NEO4J_URI is set. Without it everything is kept in memory and gone
// when the process stops, which is for trying things out.
func openStore(ctx context.Context, getenv func(string) string) (store.Store, func(), error) {
	cfg := resolveNeo4j(getenv)
	if cfg.URI == "" {
		slog.Warn("NEO4J_URI is not set: data is kept in memory and lost when the engine stops")
		return memory.New(), func() {}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	started := time.Now()
	st, err := neo4j.Open(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	slog.Info("store loaded", "uri", cfg.URI, "ms", time.Since(started).Milliseconds())
	return st, func() { _ = st.Close(context.Background()) }, nil
}

// wire picks the engine's parts: the store, the schema it remembers, the ranker that reads it, and the
// runner that trains the models the ranker serves.
func wire(ctx context.Context, st store.Store) (api.Deps, error) {
	sch, err := schema.Open(ctx, st)
	if err != nil {
		return api.Deps{}, err
	}
	return api.Deps{Schema: sch, Store: st, Ranker: rank.New(st), Trainer: learn.NewRunner(st, sch.Compiled)}, nil
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		if err := healthcheck(os.Getenv); err != nil {
			os.Stderr.WriteString("unhealthy: " + err.Error() + "\n")
			os.Exit(1)
		}
		return
	}

	listen, err := resolveListen(os.Getenv)
	if err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
	if listen.DevDefault {
		slog.Warn("using the development admin key \"key\" on loopback only; set WALRUS_ADMIN_KEY for anything else")
	}

	trainEvery, err := resolveTrainInterval(os.Getenv)
	if err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	st, closeStore, err := openStore(ctx, os.Getenv)
	if err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
	defer closeStore()
	deps, err := wire(ctx, st)
	if err != nil {
		slog.Error("could not restore the schema", "err", err)
		os.Exit(1)
	}
	instanceID := os.Getenv("WALRUS_INSTANCE_ID")
	if instanceID == "" {
		if instanceID, err = st.InstanceID(ctx, newInstanceID()); err != nil {
			slog.Error(err.Error())
			os.Exit(1)
		}
	}

	cfg := api.Config{
		AdminKey:     listen.AdminKey,
		InstanceID:   instanceID,
		InstanceName: env("WALRUS_INSTANCE_NAME", "walrus"),
		Version:      version,
	}
	if trainEvery > 0 {
		go deps.Trainer.Every(ctx, trainEvery)
		slog.Info("retraining learned models on a schedule", "every", trainEvery)
	}
	srv := &http.Server{
		Addr:              listen.Addr,
		Handler:           api.New(cfg, deps),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
	}
	slog.Info("walrus listening", "addr", listen.Addr, "instance_id", cfg.InstanceID, "instance_name", cfg.InstanceName)
	go func() {
		<-ctx.Done()
		grace, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(grace)
	}()
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("server stopped", "err", err)
		closeStore()
		os.Exit(1)
	}
	slog.Info("walrus stopped")
}
