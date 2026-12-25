package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"strings"
)

type Config struct {
	Environment string
	HTTPAddr    string
	DatabaseURL string
	RedisURL    string
	WebOrigins  []string
	// TrustedProxies are the peers (load balancers, the web BFF) whose
	// X-Forwarded-For entries are believed when deriving the client IP used for
	// rate limiting. Empty means only the socket address is used.
	TrustedProxies []netip.Prefix
}

func Load() (Config, error) {
	environment := strings.TrimSpace(os.Getenv("APP_ENV"))
	if environment == "" {
		return Config{}, errors.New("APP_ENV must be explicitly set")
	}
	if environment != "development" && environment != "test" && environment != "production" {
		return Config{}, errors.New("APP_ENV must be development, test, or production")
	}

	addr := strings.TrimSpace(os.Getenv("HTTP_ADDR"))
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	databaseURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	redisURL := strings.TrimSpace(os.Getenv("REDIS_URL"))
	if databaseURL == "" || redisURL == "" {
		return Config{}, errors.New("DATABASE_URL and REDIS_URL are required")
	}
	if err := ValidateDatabaseURL(databaseURL, environment); err != nil {
		return Config{}, err
	}
	if err := validateRedisURL(redisURL, environment); err != nil {
		return Config{}, err
	}

	origins := splitList(os.Getenv("WEB_ORIGINS"))
	if len(origins) == 0 {
		if environment == "production" {
			return Config{}, errors.New("WEB_ORIGINS must be explicitly set in production")
		}
		origins = []string{"http://localhost:3000", "http://127.0.0.1:3000"}
	}
	for _, origin := range origins {
		parsed, err := url.Parse(origin)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
			return Config{}, fmt.Errorf("WEB_ORIGINS contains an invalid origin: %q", origin)
		}
		if parsed.Scheme != "https" && !(environment != "production" && parsed.Scheme == "http") {
			return Config{}, fmt.Errorf("WEB_ORIGINS must use HTTPS in production: %q", origin)
		}
	}

	var trusted []netip.Prefix
	for _, item := range splitList(os.Getenv("TRUSTED_PROXY_CIDRS")) {
		prefix, err := netip.ParsePrefix(item)
		if err != nil {
			addr, aerr := netip.ParseAddr(item)
			if aerr != nil {
				return Config{}, fmt.Errorf("TRUSTED_PROXY_CIDRS contains an invalid entry: %q", item)
			}
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
		if prefix.Bits() == 0 {
			return Config{}, fmt.Errorf("TRUSTED_PROXY_CIDRS must not trust every address: %q", item)
		}
		trusted = append(trusted, prefix.Masked())
	}

	return Config{
		TrustedProxies: trusted,
		Environment:    environment,
		HTTPAddr:       addr,
		DatabaseURL:    databaseURL,
		RedisURL:       redisURL,
		WebOrigins:     origins,
	}, nil
}

func ValidateDatabaseURL(raw, environment string) error {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") || parsed.Host == "" || parsed.User == nil {
		return errors.New("DATABASE_URL must be a valid PostgreSQL URL with a host and username")
	}
	if environment == "production" && parsed.Query().Get("sslmode") != "verify-full" {
		return errors.New("production DATABASE_URL must use sslmode=verify-full")
	}
	return nil
}

func validateRedisURL(raw, environment string) error {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "redis" && parsed.Scheme != "rediss") || parsed.Host == "" {
		return errors.New("REDIS_URL must be a valid redis:// or rediss:// URL")
	}
	if environment == "production" && parsed.Scheme != "rediss" {
		return errors.New("production REDIS_URL must use rediss://")
	}
	password := ""
	hasPassword := false
	if parsed.User != nil {
		password, hasPassword = parsed.User.Password()
	}
	if environment == "production" && (!hasPassword || parsed.User.Username() == "" || password == "") {
		return errors.New("production REDIS_URL must include an ACL username and password")
	}
	return nil
}

func splitList(value string) []string {
	var values []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			values = append(values, item)
		}
	}
	return values
}
