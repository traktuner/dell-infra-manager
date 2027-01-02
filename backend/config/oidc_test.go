package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOIDCConfiguration(t *testing.T) {
	file := filepath.Join(t.TempDir(), "client")
	if err := os.WriteFile(file, []byte("fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	env := []string{"AUTH_METHODS=oidc", "OIDC_AUTHZ=claims", "OIDC_ISSUER=https://id.example/realms/test",
		"PUBLIC_URL=https://manager.example/", "OIDC_CLIENT_ID=manager", "OIDC_CLIENT_SECRET_FILE=" + file,
		"OIDC_ALLOWED_GROUPS=admins, /team/ops"}
	cfg, err := parseOIDC(append(env, "OIDC_AUTO_REDIRECT=true", "OIDC_BUTTON_LABEL=Sign in"), false)
	if err != nil || cfg.PublicURL != "https://manager.example" || cfg.ClientSecret != "fixture" || !cfg.AutoRedirect ||
		cfg.ButtonLabel != "Sign in" || len(cfg.AllowedGroups) != 2 || cfg.AllowedGroups[1] != "/team/ops" {
		t.Fatal("valid OIDC config rejected")
	}
	for i := range env {
		if _, err := parseOIDC(append(append([]string{}, env[:i]...), env[i+1:]...), false); err == nil {
			t.Errorf("accepted missing field %d", i)
		}
	}
	for _, override := range []string{"AUTH_METHODS=oidc,proxy", "AUTH_METHODS=", "OIDC_AUTHZ=idp", "OIDC_ALLOWED_GROUPS= ",
		"OIDC_ALLOWED_GROUPS=admins,", "OIDC_ALLOWED_GROUPS=team/ops", "OIDC_ISSUER=http://id.example",
		"PUBLIC_URL=https://manager.example/path", "PUBLIC_URL=https://name@manager.example", "OIDC_CLIENT_SECRET_FILE=/missing",
		"OIDC_AUTO_REDIRECT=ture", "OIDC_CLIENT_SECRET=", "OIDC_GROUPS=", "AUTH_METHOD=", "WEB_SESSION_BAD="} {
		if _, err := parseOIDC(append(env, override), false); err == nil {
			t.Errorf("accepted %q", override)
		}
	}
	if _, err := parseOIDC(env, true); err == nil {
		t.Error("allowed conflicting proxy mode")
	}
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := parseOIDC(env, false); err == nil {
		t.Error("allowed empty secret")
	}
	for _, proxy := range []bool{false, true} {
		if cfg, err := parseOIDC([]string{"AUTH_USER_HEADER=X-User"}, proxy); err != nil || cfg != nil {
			t.Error("legacy mode changed")
		}
	}
}

func TestLoadOIDCEnvironment(t *testing.T) {
	file := filepath.Join(t.TempDir(), "client")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AUTH_METHODS", "oidc")
	t.Setenv("OIDC_AUTHZ", "claims")
	t.Setenv("PUBLIC_URL", "https://manager.example")
	t.Setenv("OIDC_ISSUER", "https://id.example/realms/test")
	t.Setenv("OIDC_CLIENT_ID", "manager")
	t.Setenv("OIDC_CLIENT_SECRET_FILE", file)
	t.Setenv("OIDC_ALLOWED_GROUPS", "admins")
	cfg := Load()
	if cfg.Auth.OIDC == nil || !cfg.Auth.Authenticated() || cfg.Auth.Enabled {
		t.Fatal("unexpected auth mode")
	}
}
