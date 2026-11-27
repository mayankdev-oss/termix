// Package config loads and validates typed runtime configuration from environment variables.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const minJWTSecretBytes = 32

// LookupFunc resolves environment variable values by key, matching os.LookupEnv.
type LookupFunc func(key string) (string, bool)

// Config holds validated runtime settings for the Termix server.
type Config struct {
	HTTPAddr        string
	DatabaseURL     string
	JWTSecret       string
	AccessTokenTTL  time.Duration
	RefreshTokenTTL time.Duration
	AllowedOrigins  []string
	RateLimitRPS    float64
	RateLimitBurst  int
	LogLevel        slog.Level
	ShutdownTimeout time.Duration
}

// Load reads and validates configuration from the process environment.
func Load() (Config, error) {
	return LoadFrom(os.LookupEnv)
}

// LoadFrom reads and validates configuration using the supplied lookup function.
func LoadFrom(lookup LookupFunc) (Config, error) {
	var errs []error

	cfg := Config{
		HTTPAddr:        envString(lookup, "TERMIX_HTTP_ADDR", ":8080"),
		DatabaseURL:     envString(lookup, "TERMIX_DATABASE_URL", ""),
		JWTSecret:       envString(lookup, "TERMIX_JWT_SECRET", ""),
		AccessTokenTTL:  envDuration(lookup, "TERMIX_ACCESS_TOKEN_TTL", 15*time.Minute, &errs),
		RefreshTokenTTL: envDuration(lookup, "TERMIX_REFRESH_TOKEN_TTL", 7*24*time.Hour, &errs),
		AllowedOrigins:  envCSV(lookup, "TERMIX_ALLOWED_ORIGINS"),
		RateLimitRPS:    envFloat(lookup, "TERMIX_RATE_LIMIT_RPS", 10, &errs),
		RateLimitBurst:  envInt(lookup, "TERMIX_RATE_LIMIT_BURST", 20, &errs),
		LogLevel:        envLogLevel(lookup, "TERMIX_LOG_LEVEL", slog.LevelInfo, &errs),
		ShutdownTimeout: envDuration(lookup, "TERMIX_SHUTDOWN_TIMEOUT", 10*time.Second, &errs),
	}

	validate(&cfg, &errs)
	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return cfg, nil
}

// LogValue implements slog.LogValuer while redacting sensitive credentials.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("http_addr", c.HTTPAddr),
		slog.String("database_url", redactDatabaseURL(c.DatabaseURL)),
		slog.String("jwt_secret", "[REDACTED]"),
		slog.Duration("access_token_ttl", c.AccessTokenTTL),
		slog.Duration("refresh_token_ttl", c.RefreshTokenTTL),
		slog.Any("allowed_origins", c.AllowedOrigins),
		slog.Float64("rate_limit_rps", c.RateLimitRPS),
		slog.Int("rate_limit_burst", c.RateLimitBurst),
		slog.String("log_level", c.LogLevel.String()),
		slog.Duration("shutdown_timeout", c.ShutdownTimeout),
	)
}

func validate(cfg *Config, errs *[]error) {
	if _, _, err := net.SplitHostPort(cfg.HTTPAddr); err != nil {
		*errs = append(*errs, fmt.Errorf("TERMIX_HTTP_ADDR must be host:port (%q): %w", cfg.HTTPAddr, err))
	}

	if cfg.DatabaseURL == "" {
		*errs = append(*errs, errors.New("TERMIX_DATABASE_URL is required"))
	} else if err := validateDatabaseURL(cfg.DatabaseURL); err != nil {
		*errs = append(*errs, fmt.Errorf("TERMIX_DATABASE_URL invalid: %w", err))
	}

	if cfg.JWTSecret == "" {
		*errs = append(*errs, errors.New("TERMIX_JWT_SECRET is required"))
	} else if len(cfg.JWTSecret) < minJWTSecretBytes {
		*errs = append(*errs, fmt.Errorf("TERMIX_JWT_SECRET must be at least %d bytes", minJWTSecretBytes))
	}

	if cfg.AccessTokenTTL <= 0 {
		*errs = append(*errs, errors.New("TERMIX_ACCESS_TOKEN_TTL must be positive"))
	}
	if cfg.RefreshTokenTTL <= cfg.AccessTokenTTL {
		*errs = append(*errs, errors.New("TERMIX_REFRESH_TOKEN_TTL must be greater than TERMIX_ACCESS_TOKEN_TTL"))
	}
	if cfg.ShutdownTimeout <= 0 {
		*errs = append(*errs, errors.New("TERMIX_SHUTDOWN_TIMEOUT must be positive"))
	}

	if math.IsNaN(cfg.RateLimitRPS) || math.IsInf(cfg.RateLimitRPS, 0) || cfg.RateLimitRPS <= 0 {
		*errs = append(*errs, errors.New("TERMIX_RATE_LIMIT_RPS must be a finite positive number"))
	}
	if cfg.RateLimitBurst <= 0 {
		*errs = append(*errs, errors.New("TERMIX_RATE_LIMIT_BURST must be positive"))
	}

	for _, origin := range cfg.AllowedOrigins {
		if err := validateOrigin(origin); err != nil {
			*errs = append(*errs, fmt.Errorf("TERMIX_ALLOWED_ORIGINS entry %q invalid: %w", origin, err))
		}
	}
}

func validateDatabaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return errors.New("missing host")
	}
	return nil
}

func validateOrigin(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return errors.New("missing host")
	}
	return nil
}

func redactDatabaseURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "[INVALID_URL]"
	}
	return u.Redacted()
}

func envString(lookup LookupFunc, key, fallback string) string {
	v, ok := lookup(key)
	if !ok {
		return fallback
	}
	return strings.TrimSpace(v)
}

func envDuration(lookup LookupFunc, key string, fallback time.Duration, errs *[]error) time.Duration {
	v, ok := lookup(key)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil {
		*errs = append(*errs, fmt.Errorf("%s invalid duration %q: %w", key, v, err))
		return 0
	}
	return d
}

func envFloat(lookup LookupFunc, key string, fallback float64, errs *[]error) float64 {
	v, ok := lookup(key)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("%s invalid float %q: %w", key, v, err))
		return 0
	}
	return f
}

func envInt(lookup LookupFunc, key string, fallback int, errs *[]error) int {
	v, ok := lookup(key)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		*errs = append(*errs, fmt.Errorf("%s invalid integer %q: %w", key, v, err))
		return 0
	}
	return n
}

func envCSV(lookup LookupFunc, key string) []string {
	v, ok := lookup(key)
	if !ok || strings.TrimSpace(v) == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func envLogLevel(lookup LookupFunc, key string, fallback slog.Level, errs *[]error) slog.Level {
	v, ok := lookup(key)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "debug":
		return slog.LevelDebug
	case "info":
		return slog.LevelInfo
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		*errs = append(*errs, fmt.Errorf("%s invalid log level %q", key, v))
		return fallback
	}
}
