package config

import (
	"bytes"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"
)

func mapLookup(env map[string]string) LookupFunc {
	return func(key string) (string, bool) {
		v, ok := env[key]
		return v, ok
	}
}

func validBaseEnv() map[string]string {
	return map[string]string{
		"TERMIX_DATABASE_URL": "postgres://termix:supersecretpw@localhost:5432/termix?sslmode=disable",
		"TERMIX_JWT_SECRET":   "0123456789abcdef0123456789abcdef",
	}
}

func TestLoadFromDefaults(t *testing.T) {
	cfg, err := LoadFrom(mapLookup(validBaseEnv()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.HTTPAddr != ":8080" {
		t.Errorf("HTTPAddr = %q, want :8080", cfg.HTTPAddr)
	}
	if cfg.AccessTokenTTL != 15*time.Minute {
		t.Errorf("AccessTokenTTL = %v, want 15m", cfg.AccessTokenTTL)
	}
	if cfg.RefreshTokenTTL != 7*24*time.Hour {
		t.Errorf("RefreshTokenTTL = %v, want 168h", cfg.RefreshTokenTTL)
	}
	if cfg.RateLimitRPS != 10 || cfg.RateLimitBurst != 20 {
		t.Errorf("rate limit = (%v, %d), want (10, 20)", cfg.RateLimitRPS, cfg.RateLimitBurst)
	}
	if cfg.LogLevel != slog.LevelInfo {
		t.Errorf("LogLevel = %v, want INFO", cfg.LogLevel)
	}
	if cfg.ShutdownTimeout != 10*time.Second {
		t.Errorf("ShutdownTimeout = %v, want 10s", cfg.ShutdownTimeout)
	}
	if cfg.AllowedOrigins != nil {
		t.Errorf("AllowedOrigins = %v, want nil", cfg.AllowedOrigins)
	}
}

func TestLoadFromCustomValues(t *testing.T) {
	env := validBaseEnv()
	env["TERMIX_HTTP_ADDR"] = "127.0.0.1:9090"
	env["TERMIX_ACCESS_TOKEN_TTL"] = "5m"
	env["TERMIX_REFRESH_TOKEN_TTL"] = "24h"
	env["TERMIX_ALLOWED_ORIGINS"] = " https://app.example.com , , http://localhost:3000 "
	env["TERMIX_RATE_LIMIT_RPS"] = "25.5"
	env["TERMIX_RATE_LIMIT_BURST"] = "50"
	env["TERMIX_LOG_LEVEL"] = "DEBUG"
	env["TERMIX_SHUTDOWN_TIMEOUT"] = "3s"

	cfg, err := LoadFrom(mapLookup(env))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.HTTPAddr != "127.0.0.1:9090" {
		t.Errorf("HTTPAddr = %q, want 127.0.0.1:9090", cfg.HTTPAddr)
	}
	wantOrigins := []string{"https://app.example.com", "http://localhost:3000"}
	if !slices.Equal(cfg.AllowedOrigins, wantOrigins) {
		t.Errorf("AllowedOrigins = %v, want %v", cfg.AllowedOrigins, wantOrigins)
	}
	if cfg.RateLimitRPS != 25.5 || cfg.RateLimitBurst != 50 {
		t.Errorf("rate limit = (%v, %d), want (25.5, 50)", cfg.RateLimitRPS, cfg.RateLimitBurst)
	}
	if cfg.LogLevel != slog.LevelDebug {
		t.Errorf("LogLevel = %v, want DEBUG", cfg.LogLevel)
	}
}

func TestLoadFromValidationErrors(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(map[string]string)
		wantErr string
	}{
		{
			name: "missing database url",
			mutate: func(m map[string]string) {
				delete(m, "TERMIX_DATABASE_URL")
			},
			wantErr: "TERMIX_DATABASE_URL is required",
		},
		{
			name: "invalid database scheme",
			mutate: func(m map[string]string) {
				m["TERMIX_DATABASE_URL"] = "mysql://localhost:3306/termix"
			},
			wantErr: "unsupported scheme",
		},
		{
			name: "short jwt secret",
			mutate: func(m map[string]string) {
				m["TERMIX_JWT_SECRET"] = "too-short"
			},
			wantErr: "at least 32 bytes",
		},
		{
			name: "invalid http addr",
			mutate: func(m map[string]string) {
				m["TERMIX_HTTP_ADDR"] = "invalid-no-port"
			},
			wantErr: "TERMIX_HTTP_ADDR",
		},
		{
			name: "refresh ttl not greater than access ttl",
			mutate: func(m map[string]string) {
				m["TERMIX_ACCESS_TOKEN_TTL"] = "1h"
				m["TERMIX_REFRESH_TOKEN_TTL"] = "30m"
			},
			wantErr: "TERMIX_REFRESH_TOKEN_TTL must be greater",
		},
		{
			name: "invalid rate limit rps",
			mutate: func(m map[string]string) {
				m["TERMIX_RATE_LIMIT_RPS"] = "-5"
			},
			wantErr: "TERMIX_RATE_LIMIT_RPS",
		},
		{
			name: "NaN rate limit rps",
			mutate: func(m map[string]string) {
				m["TERMIX_RATE_LIMIT_RPS"] = "NaN"
			},
			wantErr: "TERMIX_RATE_LIMIT_RPS",
		},
		{
			name: "invalid origin",
			mutate: func(m map[string]string) {
				m["TERMIX_ALLOWED_ORIGINS"] = "ftp://bad.example.com"
			},
			wantErr: "TERMIX_ALLOWED_ORIGINS",
		},
		{
			name: "invalid log level",
			mutate: func(m map[string]string) {
				m["TERMIX_LOG_LEVEL"] = "verbose"
			},
			wantErr: "TERMIX_LOG_LEVEL",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := validBaseEnv()
			tc.mutate(env)
			_, err := LoadFrom(mapLookup(env))
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestConfigLogValueRedactsSecrets(t *testing.T) {
	cfg, err := LoadFrom(mapLookup(validBaseEnv()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	logger.Info("startup", "config", cfg)

	out := buf.String()
	if strings.Contains(out, "supersecretpw") {
		t.Fatalf("database password leaked in log output: %s", out)
	}
	if strings.Contains(out, "0123456789abcdef") {
		t.Fatalf("jwt secret leaked in log output: %s", out)
	}
	if !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker in log output: %s", out)
	}
}
