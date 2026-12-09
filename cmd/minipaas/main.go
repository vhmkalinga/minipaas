// Command minipaas is a single-binary PaaS: git push in, live HTTPS URL out.
//
//	minipaas         run the server
//	minipaas hook    the git post-receive hook (installed into every app repo)
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/vhmkalinga/minipaas/internal/api"
	"github.com/vhmkalinga/minipaas/internal/caddy"
	"github.com/vhmkalinga/minipaas/internal/config"
	"github.com/vhmkalinga/minipaas/internal/deploy"
	"github.com/vhmkalinga/minipaas/internal/docker"
	"github.com/vhmkalinga/minipaas/internal/gitserver"
	"github.com/vhmkalinga/minipaas/internal/logs"
	"github.com/vhmkalinga/minipaas/internal/store"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "hook" {
		os.Exit(gitserver.RunHook(os.Stdin, os.Stdout))
	}
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("minipaas: ")
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.json"))
	if err != nil {
		return err
	}
	hub, err := logs.NewHub(cfg.LogsDir())
	if err != nil {
		return err
	}
	dk := docker.New(cfg.DockerSocket)
	pctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := dk.Ping(pctx); err != nil {
		return err
	}

	router := caddy.New(cfg.CaddyAdmin, cfg.CaddyOrigin,
		caddy.Route{Host: cfg.Domain, Upstream: cfg.SelfUpstream}, cfg.TLS, cfg.ACMEEmail)
	dep := deploy.New(cfg, st, dk, router, hub)

	// The hook runs as a child of this process (git http-backend → git
	// receive-pack → hook), so it reaches us on loopback with a secret that
	// lives only for this process's lifetime.
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return err
	}
	hookSecret := hex.EncodeToString(secret)
	_, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		return err
	}
	git, err := gitserver.New(cfg.ReposDir(), cfg.Token, "http://127.0.0.1:"+port, hookSecret, st)
	if err != nil {
		return err
	}

	dep.Reconcile(context.Background())

	a := &api.API{Cfg: cfg, Store: st, Deployer: dep, Docker: dk, Logs: hub, Git: git, HookSecret: hookSecret}
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           a.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// No read/write timeouts: pushes, builds and log streams run long.
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	log.Printf("listening on %s; dashboard at %s://%s", cfg.Listen, cfg.Scheme(), cfg.Domain)
	if err := api.Serve(ctx, srv); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}
