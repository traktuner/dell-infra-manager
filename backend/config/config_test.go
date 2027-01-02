package config

import "testing"

func TestEnvironmentOverridesNestedAuthDefaults(t *testing.T) {
	t.Setenv("AUTH_ENABLED", "true")
	t.Setenv("AUTH_USER_HEADER", "X-Test-User")
	cfg := Load()
	if !cfg.Auth.Enabled || cfg.Auth.UserHeader != "X-Test-User" {
		t.Fatal("auth environment overrides were ignored")
	}
}
