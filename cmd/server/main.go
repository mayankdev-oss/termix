package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/mayankdev-oss/termix/internal/auth"
	"github.com/mayankdev-oss/termix/internal/chat"
	"github.com/mayankdev-oss/termix/internal/config"
	"github.com/mayankdev-oss/termix/internal/httpapi"
	"github.com/mayankdev-oss/termix/internal/realtime"
	"github.com/mayankdev-oss/termix/internal/storage"
)

func main() {
	if err := run(); err != nil {
		slog.Error("server_exited", slog.String("error", err.Error()))
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: cfg.LogLevel,
	}))
	logger.Info("starting_termix_server", slog.Any("config", cfg))

	if err := storage.RunMigrations(cfg.DatabaseURL); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := storage.NewPool(ctx, cfg.DatabaseURL, storage.DefaultPoolOptions())
	if err != nil {
		return err
	}
	defer pool.Close()

	repo := storage.NewRepository(pool)
	if _, err := repo.SeedGlobalChat(ctx); err != nil {
		return err
	}

	tokens, err := auth.NewTokenManager(cfg.JWTSecret, cfg.AccessTokenTTL)
	if err != nil {
		return err
	}

	authSvc := auth.NewService(repo, tokens)
	chatSvc := chat.NewService(repo)
	hub := realtime.NewHub()

	wsHandler := httpapi.NewWSHandler(hub, chatSvc, httpapi.WSConfig{
		Members:        repo,
		AllowedOrigins: cfg.AllowedOrigins,
		Logger:         logger,
	})

	router := httpapi.NewRouter(httpapi.Dependencies{
		Auth:      authSvc,
		History:   repo,
		Tokens:    tokens,
		WSHandler: wsHandler,
		Logger:    logger,
	})

	srv := httpapi.NewHTTPServer(cfg.HTTPAddr, router)
	srv.RegisterOnShutdown(hub.CloseAll)
	logger.Info("termix_server_listening", slog.String("addr", cfg.HTTPAddr))
	return httpapi.ServeWithGracefulShutdown(ctx, srv, cfg.ShutdownTimeout, logger)
}
