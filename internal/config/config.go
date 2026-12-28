// Package config reads service configuration from environment variables
// (12-factor style; docker-compose sets them).
package config

import (
	"os"
	"strconv"
	"strings"
	"time"
)

func String(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func Int(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

func Float(key string, def float64) float64 {
	if v, err := strconv.ParseFloat(os.Getenv(key), 64); err == nil {
		return v
	}
	return def
}

func Bool(key string, def bool) bool {
	if v, err := strconv.ParseBool(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

func Duration(key string, def time.Duration) time.Duration {
	if v, err := time.ParseDuration(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

func List(key, def string) []string {
	var out []string
	for _, p := range strings.Split(String(key, def), ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Common holds settings shared by every service.
type Common struct {
	HTTPAddr     string
	RedisAddr    string
	PostgresDSN  string
	KafkaBrokers []string
	OSRMURL      string
	Index        string // h3 | hexgrid
}

func LoadCommon(defaultAddr string) Common {
	return Common{
		HTTPAddr:     String("HTTP_ADDR", defaultAddr),
		RedisAddr:    String("REDIS_ADDR", "localhost:6379"),
		PostgresDSN:  String("POSTGRES_DSN", "postgres://swift:swift@localhost:5432/swiftdispatch?sslmode=disable"),
		KafkaBrokers: List("KAFKA_BROKERS", "localhost:19092"),
		OSRMURL:      String("OSRM_URL", "http://localhost:5000"),
		Index:        String("SPATIAL_INDEX", "h3"),
	}
}
