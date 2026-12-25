package config

import "testing"

func TestLoadFailsClosedWithoutEnvironment(t *testing.T) {
	t.Setenv("APP_ENV", "")
	t.Setenv("DATABASE_URL", "postgres://app:secret@localhost/beginity?sslmode=disable")
	t.Setenv("REDIS_URL", "redis://default:secret@localhost:6379/0")

	if _, err := Load(); err == nil {
		t.Fatal("expected config to require an explicit APP_ENV")
	}
}

func TestLoadRequiresStrictProductionTransport(t *testing.T) {
	setProductionEnvironment(t)
	t.Setenv("DATABASE_URL", "postgres://app:secret@db.example/beginity?sslmode=require")

	if _, err := Load(); err == nil {
		t.Fatal("expected production config to reject sslmode=require")
	}
}

func TestLoadRejectsWildcardOrigins(t *testing.T) {
	setProductionEnvironment(t)
	t.Setenv("DATABASE_URL", "postgres://app:secret@db.example/beginity?sslmode=verify-full")
	t.Setenv("WEB_ORIGINS", "*")

	if _, err := Load(); err == nil {
		t.Fatal("expected production config to reject wildcard origin")
	}
}

func TestLoadAcceptsStrictProductionConfig(t *testing.T) {
	setProductionEnvironment(t)
	t.Setenv("DATABASE_URL", "postgres://app:secret@db.example/beginity?sslmode=verify-full")
	t.Setenv("REDIS_URL", "rediss://beginity:secret@cache.example:6380/0")
	t.Setenv("WEB_ORIGINS", "https://beginity.example")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if len(cfg.WebOrigins) != 1 || cfg.WebOrigins[0] != "https://beginity.example" {
		t.Fatalf("unexpected origins: %#v", cfg.WebOrigins)
	}
}

func setProductionEnvironment(t *testing.T) {
	t.Helper()
	t.Setenv("APP_ENV", "production")
	t.Setenv("HTTP_ADDR", ":8080")
	t.Setenv("REDIS_URL", "rediss://beginity:secret@cache.example:6380/0")
	t.Setenv("WEB_ORIGINS", "https://beginity.example")
}
