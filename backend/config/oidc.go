package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// OIDC is environment-only. Proxy authentication remains a separate opt-in.
type OIDCConfig struct {
	PublicURL, Issuer, ClientID, ClientSecret string
	AllowedGroups                             []string
	ButtonLabel                               string
	AutoRedirect                              bool
}

func (a AuthConfig) Authenticated() bool { return a.Enabled || a.OIDC != nil }

func parseOIDC(env []string, proxy bool) (*OIDCConfig, error) {
	values := map[string]string{}
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		switch key {
		case "AUTH_ENABLED", "AUTH_USER_HEADER", "AUTH_NAME_HEADER", "AUTH_GROUP_HEADER":
			continue
		case "AUTH_METHODS", "PUBLIC_URL", "OIDC_ISSUER", "OIDC_CLIENT_ID", "OIDC_CLIENT_SECRET_FILE",
			"OIDC_AUTHZ", "OIDC_ALLOWED_GROUPS", "OIDC_BUTTON_LABEL", "OIDC_AUTO_REDIRECT":
			values[key] = strings.TrimSpace(value)
		default:
			if strings.HasPrefix(key, "OIDC_") || strings.HasPrefix(key, "AUTH_") || strings.HasPrefix(key, "WEB_SESSION_") {
				return nil, fmt.Errorf("unknown authentication variable %s", key)
			}
		}
	}
	if len(values) == 0 {
		return nil, nil
	}
	if proxy || values["AUTH_METHODS"] != "oidc" || values["OIDC_AUTHZ"] != "claims" {
		return nil, errors.New("OIDC requires AUTH_METHODS=oidc, OIDC_AUTHZ=claims and proxy authentication disabled")
	}
	cfg := &OIDCConfig{
		PublicURL: strings.TrimSuffix(values["PUBLIC_URL"], "/"),
		Issuer:    values["OIDC_ISSUER"], ClientID: values["OIDC_CLIENT_ID"],
		ButtonLabel: values["OIDC_BUTTON_LABEL"],
	}
	for name, raw := range map[string]string{"PUBLIC_URL": cfg.PublicURL, "OIDC_ISSUER": cfg.Issuer} {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
			strings.ContainsAny(raw, "?#") || (name == "PUBLIC_URL" && u.Path != "") {
			return nil, fmt.Errorf("%s must be an HTTPS URL without credentials, query or fragment (origin only for PUBLIC_URL)", name)
		}
	}
	if cfg.ClientID == "" {
		return nil, errors.New("OIDC_CLIENT_ID is required")
	}
	for _, entry := range strings.Split(values["OIDC_ALLOWED_GROUPS"], ",") {
		group := strings.TrimSpace(entry)
		if group == "" || group == "/" || (strings.Contains(group, "/") && !strings.HasPrefix(group, "/")) {
			return nil, errors.New("OIDC_ALLOWED_GROUPS requires nonempty group names or absolute paths")
		}
		cfg.AllowedGroups = append(cfg.AllowedGroups, group)
	}
	if cfg.ButtonLabel == "" {
		cfg.ButtonLabel = "Sign in with single sign-on"
	}
	switch values["OIDC_AUTO_REDIRECT"] {
	case "true":
		cfg.AutoRedirect = true
	case "false", "":
	default:
		return nil, errors.New("OIDC_AUTO_REDIRECT must be true or false")
	}
	secret, err := os.ReadFile(values["OIDC_CLIENT_SECRET_FILE"])
	if err != nil || len(strings.TrimSpace(string(secret))) == 0 {
		return nil, errors.New("OIDC_CLIENT_SECRET_FILE must name a readable, nonempty secret")
	}
	cfg.ClientSecret = strings.TrimSpace(string(secret))
	return cfg, nil
}
