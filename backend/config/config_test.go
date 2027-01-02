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

func TestKubernetesServiceLinkDoesNotOverrideListenPort(t *testing.T) {
	t.Setenv("SERVER_PORT", "tcp://10.96.0.3:8080")
	t.Setenv("DELL_INFRA_MANAGER_SERVER_PORT", "")
	if got := Load().Server.Port; got != "8080" {
		t.Errorf("listen port %q, want default 8080", got)
	}
	t.Setenv("SERVER_PORT", "8123")
	if got := Load().Server.Port; got != "8123" {
		t.Errorf("legacy numeric listen port %q, want 8123", got)
	}
	t.Setenv("DELL_INFRA_MANAGER_SERVER_PORT", "8124")
	if got := Load().Server.Port; got != "8124" {
		t.Errorf("namespaced listen port %q, want 8124", got)
	}
}

func TestNamespacedPortRequiresValidNumber(t *testing.T) {
	t.Setenv("SERVER_PORT", "tcp://10.96.0.3:8080")
	for _, value := range []string{"tcp://localhost:80", "-1", "65536", "abc"} {
		t.Setenv("DELL_INFRA_MANAGER_SERVER_PORT", value)
		if got := Load().Server.Port; got != "8080" {
			t.Errorf("invalid port %q overrode default: %q", value, got)
		}
	}
	t.Setenv("SERVER_PORT", "8123")
	if got := Load().Server.Port; got != "8123" {
		t.Errorf("invalid namespaced port masked valid fallback: %q", got)
	}
}
