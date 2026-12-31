package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/agjmills/trove/internal/auth"
	"github.com/agjmills/trove/internal/config"
	"github.com/agjmills/trove/internal/database"
	"github.com/agjmills/trove/internal/handlers"
	"github.com/agjmills/trove/internal/logger"
	internalMiddleware "github.com/agjmills/trove/internal/middleware"
	"github.com/agjmills/trove/internal/oidc"
	"github.com/agjmills/trove/internal/routes"
	"github.com/agjmills/trove/internal/services"
	"github.com/agjmills/trove/internal/storage"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("Failed to load configuration: %v", err)
	}

	// Initialize structured logger
	logger.Init(cfg.Env)

	logger.Info("configuration loaded",
		"max_upload_mb", float64(cfg.MaxUploadSize)/(1024*1024),
		"default_quota_gb", float64(cfg.DefaultUserQuota)/(1024*1024*1024),
		"env", cfg.Env,
	)

	db, err := database.Connect(cfg)
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}

	if err := database.Migrate(db); err != nil {
		log.Fatalf("Failed to run migrations: %v", err)
	}

	if err := handlers.LoadTemplates(); err != nil {
		log.Fatalf("Failed to load templates: %v", err)
	}

	if err := internalMiddleware.LoadErrorTemplates(); err != nil {
		log.Fatalf("Failed to load error templates: %v", err)
	}

	storageService, err := storage.NewBackendFromConfig(cfg)
	if err != nil {
		log.Fatalf("Failed to initialize storage backend: %v", err)
	}

	sessionManager, err := auth.NewSessionManager(db, cfg)
	if err != nil {
		log.Fatalf("Failed to initialize session manager: %v", err)
	}

	if cfg.Env == "production" && len(cfg.TrustedProxyCIDRs) == 0 {
		logger.Warn("TRUSTED_PROXY_CIDRS is not set: behind a reverse proxy, all clients share one rate limit")
	}

	// Repair data left behind by earlier versions
	if err := services.PurgeDeletedUsers(context.Background(), db, storageService); err != nil {
		logger.Error("failed to purge deleted users", "error", err)
	}
	if err := services.RecalculateStorageUsage(db); err != nil {
		logger.Error("failed to recalculate storage usage", "error", err)
	}

	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	r.Use(routes.ClientIP(cfg.TrustedProxyCIDRs))
	r.Use(internalMiddleware.WriteTimeout(2 * time.Minute))
	r.Use(internalMiddleware.LoggingMiddleware)
	r.Use(internalMiddleware.RecoverMiddleware)
	r.Use(internalMiddleware.SecurityHeaders)

	var oidcProvider *oidc.Provider
	if cfg.OIDCEnabled {
		oidcProvider, err = oidc.New(context.Background(), cfg)
		if err != nil {
			log.Fatalf("Failed to initialize OIDC provider: %v", err)
		}
		logger.Info("OIDC provider initialised", "issuer", cfg.OIDCIssuerURL)
	}

	versionInfo := fmt.Sprintf("%s (commit: %s, built: %s)", version, commit, date)
	fileHandler, deletedHandler := routes.Setup(r, db, cfg, storageService, sessionManager, oidcProvider, versionInfo)

	if err := fileHandler.ResumeInterruptedUploads(); err != nil {
		logger.Error("failed to resume interrupted uploads", "error", err)
	}

	// Start upload session cleanup worker
	uploadCleanupTicker := time.NewTicker(1 * time.Hour)
	uploadCleanupDone := make(chan struct{})

	chunkedUploads := services.NewChunkedUploadService(db, cfg, storageService)
	go func() {
		// Run initial cleanup immediately on startup
		if err := chunkedUploads.CleanupExpired(); err != nil {
			logger.Error("initial upload cleanup failed", "error", err)
		}

		for {
			select {
			case <-uploadCleanupTicker.C:
				if err := chunkedUploads.CleanupExpired(); err != nil {
					logger.Error("upload cleanup failed", "error", err)
				}
			case <-uploadCleanupDone:
				uploadCleanupTicker.Stop()
				return
			}
		}
	}()

	addr := fmt.Sprintf("%s:%s", cfg.Host, cfg.Port)
	logger.Info("starting trove server",
		"address", addr,
		"environment", cfg.Env,
		"version", versionInfo,
	)

	// ReadHeaderTimeout protects against Slowloris attacks while allowing
	// unlimited body streaming for multi-gigabyte uploads. Responses are covered
	// by the WriteTimeout middleware; the server's own WriteTimeout would cut off
	// large downloads.
	server := &http.Server{
		Addr:              addr,
		Handler:           r,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	server.RegisterOnShutdown(fileHandler.StopStreams)

	// Graceful shutdown support. ListenAndServe returns as soon as shutdown
	// starts, so main has to wait for it to finish.
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)

		sigChan := make(chan os.Signal, 1)
		signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
		<-sigChan

		// Stop accepting requests and let running ones finish first, because
		// they can still add uploads to the queue.
		logger.Info("shutdown signal received, finishing active requests...")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			logger.Error("closing remaining connections", "error", err)
			_ = server.Close()
		}

		logger.Info("draining upload queue...")
		fileHandler.Shutdown()

		// Stop the cleanup workers
		deletedHandler.Shutdown()
		close(uploadCleanupDone)
	}()

	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("Server failed to start: %v", err)
	}
	<-shutdownDone

	logger.Info("server shutdown complete")
}
