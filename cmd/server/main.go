package main

import (
	"context"
	"database/sql"
	"embed"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"example.com/movie-picker-backend/internal/app"
	"example.com/movie-picker-backend/internal/catalog"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

//go:embed migrations/*.sql
var migrations embed.FS

func main() {
	url := os.Getenv("DATABASE_URL")
	secret := os.Getenv("JWT_SECRET")
	if url == "" || len(secret) < 32 {
		slog.Error("DATABASE_URL and JWT_SECRET (32+ chars) required")
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	sqlDB, e := sql.Open("pgx", url)
	if e != nil {
		slog.Error("db open", "error", e)
		os.Exit(1)
	}
	defer sqlDB.Close()
	goose.SetBaseFS(migrations)
	if e = goose.SetDialect("postgres"); e != nil {
		slog.Error("migration dialect", "error", e)
		os.Exit(1)
	}
	if e = goose.UpContext(ctx, sqlDB, "migrations"); e != nil {
		slog.Error("migration", "error", e)
		os.Exit(1)
	}
	pool, e := pgxpool.New(ctx, url)
	if e != nil {
		slog.Error("db pool", "error", e)
		os.Exit(1)
	}
	defer pool.Close()
	if e = pool.Ping(ctx); e != nil {
		slog.Error("db ping", "error", e)
		os.Exit(1)
	}
	var c catalog.Client
	if os.Getenv("CATALOG_MODE") == "mock" {
		c = catalog.Mock{}
	} else {
		c = catalog.TMDB{Key: os.Getenv("TMDB_API_KEY"), BaseURL: os.Getenv("TMDB_BASE_URL")}
	}
	origins := []string{}
	if v := os.Getenv("WS_ALLOWED_ORIGINS"); v != "" {
		origins = strings.Split(v, ",")
	}
	addr := os.Getenv("HTTP_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	server := &http.Server{Addr: addr, Handler: app.New(pool, c, secret, origins).Router(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	go func() {
		slog.Info("server listening", "addr", addr)
		if e := server.ListenAndServe(); e != nil && e != http.ErrServerClosed {
			slog.Error("http server", "error", e)
			stop()
		}
	}()
	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdownCtx)
}
