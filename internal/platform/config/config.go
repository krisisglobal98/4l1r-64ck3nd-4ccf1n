// Package config reads the Accounting service settings from the environment, after loading a local .env file if present.
package config

import (
	"bufio"
	"errors"
	"os"
	"regexp"
	"strings"
)

type Config struct {
	Port        string
	DatabaseURL string
	// DefaultUser (username) and DefaultUserID (UUID) act for every request in default-user mode.
	DefaultUser   string
	DefaultUserID string
	LogLevel      string
	// AuthMode is "jwt" (tokens of the Authentication service, checked against its JWKS) or "default-user"
	// (every request acts as DefaultUser with full access: development and the e2e suite only).
	AuthMode   string
	JWKSURL    string
	AuthIssuer string
	// DefaultTenantID is the tenant of the default user (ACCT_AUTH_MODE=default-user).
	DefaultTenantID string
	// PMURL is the Portal Master service: the masters the books rest on, number patterns, parameters.
	PMURL string
	// AuthURL and ServiceSecret get this service's own token (background work: recurring journals, completeness).
	AuthURL       string
	ServiceSecret string
	// FFURL is the Freight Forwarding service (completeness summary of its accounting events).
	FFURL string
}

func Load() (Config, error) {
	loadDotEnv(".env")
	c := Config{
		Port:            get("PORT", "8115"),
		DatabaseURL:     os.Getenv("DATABASE_URL"),
		DefaultUser:     get("ACCT_DEFAULT_USER", "admin"),
		DefaultUserID:   get("ACCT_DEFAULT_USER_ID", "00000000-0000-7000-8000-000000000001"),
		LogLevel:        get("LOG_LEVEL", "info"),
		AuthMode:        get("ACCT_AUTH_MODE", "jwt"),
		JWKSURL:         get("ACCT_AUTH_JWKS_URL", "http://localhost:8083/.well-known/jwks.json"),
		AuthIssuer:      get("ACCT_AUTH_ISSUER", "alir-auth"),
		DefaultTenantID: get("ACCT_DEFAULT_TENANT_ID", "00000000-0000-7000-8000-0000000000a1"),
		PMURL:           strings.TrimRight(get("ACCT_PM_URL", "http://localhost:8081"), "/"),
		AuthURL:         strings.TrimRight(get("ACCT_AUTH_URL", "http://localhost:8083"), "/"),
		ServiceSecret:   os.Getenv("ACCT_SERVICE_SECRET"),
		FFURL:           strings.TrimRight(get("ACCT_FF_URL", "http://localhost:8085"), "/"),
	}
	if c.AuthMode != "jwt" && c.AuthMode != "default-user" {
		return c, errors.New(`ACCT_AUTH_MODE must be "jwt" or "default-user"`)
	}
	if c.DatabaseURL == "" {
		return c, errors.New("DATABASE_URL is not set (see .env.example)")
	}
	if !uuidPattern.MatchString(c.DefaultUserID) {
		return c, errors.New("ACCT_DEFAULT_USER_ID must be a UUID")
	}
	return c, nil
}

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func get(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// loadDotEnv sets KEY=VALUE lines of the file; variables already in the environment win.
func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.Trim(strings.TrimSpace(v), `"'`)
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
		}
	}
}
