package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/api/router"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/storage"
)

// NewPGNode opens isolated PostgreSQL 17 foreground/background pools, executes
// idempotent schema migrations under a PostgreSQL transaction advisory lock
// (zero leader role split), wires production substrates, and returns a Node.
func NewPGNode(ctx context.Context, cfg Config) (*Node, error) {
	cfg = cfg.withDefaults()
	if err := cfg.ValidateForPG(); err != nil {
		return nil, err
	}

	logger := slog.Default()

	var preLC lifecycleGroup
	ok := false
	defer func() {
		if !ok {
			_ = preLC.Close(context.Background())
		}
	}()

	pools, err := pg.Open(ctx, cfg.pgConfig())
	if err != nil {
		return nil, fmt.Errorf("goby: open postgres pools: %w", err)
	}
	preLC.AddCloser("pg_pools", func(context.Context) error { pools.Close(); return nil })

	if err := pg.Migrate(ctx, pools.Background); err != nil {
		return nil, fmt.Errorf("goby: migrate postgres schema: %w", err)
	}

	customPool := pools.Background
	if customPool == nil {
		customPool = pools.Foreground
	}
	customBlobs, derivedBlobs, err := blob.BuildStores(blob.StoreConfig{
		BlobDir: cfg.BlobDir,
	}, customPool)
	if err != nil {
		return nil, fmt.Errorf("goby: %w", err)
	}

	storageReg := storage.NewBackendRegistry(cfg.storageRegistryConfig())
	preLC.AddCloser("storage_registry", func(context.Context) error { storageReg.Close(); return nil })

	deps := Dependencies{
		Logger:       logger,
		Pools:        pools,
		CustomBlobs:  customBlobs,
		Blobs:        derivedBlobs,
		IdentityOpts: []identity.Option{identity.WithRequireAuthGen(true)},
	}
	fillPGDependencies(cfg, pools, storageReg, &deps)

	node, err := NewNode(cfg, deps)
	if err != nil {
		return nil, err
	}
	// Transfer ownership of storageReg and pools to node's LIFO lifecycleGroup
	// so storage closes before PG pools and both close after all services drain.
	node.lifecycle.PrependCloser("storage_registry", func(context.Context) error { storageReg.Close(); return nil })
	node.lifecycle.PrependCloser("pg_pools", func(context.Context) error { pools.Close(); return nil })
	if node.ticketSigner != nil {
		node.ticketSigner.SetRequireAuthGen(true)
	}
	ok = true
	if err := adminapi.ApplyEnvBootstrap(ctx, cfg.envBootstrapConfig(node, deps.LibraryAdmin)); err != nil {
		_ = node.Close(context.Background())
		return nil, err
	}
	return node, nil
}

// Start warms caches, launches background loops (playstate flush, job runner,
// protocol adapters), and binds the HTTP server when ListenAddr is set. On partial
// failure, already-started components are rolled back in strict LIFO order.
func (n *Node) Start(ctx context.Context) error {
	return n.lifecycle.Start(ctx)
}

// Close gracefully shuts down HTTP listeners, flushes dirty playstate, stops
// background workers, closes media/font/scheduler/search/helper runtimes, and
// releases owned storage and PostgreSQL pools in strict LIFO order.
func (n *Node) Close(ctx context.Context) error {
	return n.lifecycle.Close(ctx)
}

func (n *Node) startPrimaryListener(_ context.Context) error {
	addr := strings.TrimSpace(n.cfg.ListenAddr)
	if addr == "" {
		return nil
	}
	ln, srv, err := n.startHTTPListener("primary", addr, n.primaryHandler, "enable_emby", n.cfg.EnableEmby)
	if err != nil {
		return err
	}
	n.mu.Lock()
	n.primaryLn, n.primarySrv = ln, srv
	n.mu.Unlock()
	return nil
}

func (n *Node) stopPrimaryListener(ctx context.Context) error {
	n.mu.Lock()
	primarySrv := n.primarySrv
	n.primarySrv = nil
	n.mu.Unlock()

	var err error
	if primarySrv != nil {
		if sErr := primarySrv.Shutdown(ctx); sErr != nil {
			_ = primarySrv.Close()
			err = sErr
		}
	}
	n.srvWG.Wait()
	return err
}

func (n *Node) startHTTPListener(label, addr string, handler http.Handler, extraAttrs ...any) (net.Listener, *http.Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("goby: listen %s %s: %w", label, addr, err)
	}
	srv := &http.Server{
		Handler:           handler,
		Protocols:         router.NewH2CProtocols(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	logAttrs := append([]any{"node_id", n.cfg.NodeID, "addr", ln.Addr().String()}, extraAttrs...)
	n.srvWG.Add(1)
	go func() {
		defer n.srvWG.Done()
		n.logger.Info("goby "+label+" listener started", logAttrs...)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			n.logger.Error(label+" HTTP server exited with error", "node_id", n.cfg.NodeID, "err", err)
		}
	}()
	return ln, srv, nil
}
