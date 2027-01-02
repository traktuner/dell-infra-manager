package config

import (
	"errors"
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/viper"
)

type Config struct {
	Server   ServerConfig   `mapstructure:"server"`
	Database DatabaseConfig `mapstructure:"database"`
	Security SecurityConfig `mapstructure:"security"`
	Polling  PollingConfig  `mapstructure:"polling"`
	Dell     DellConfig     `mapstructure:"dell_catalog"`
	Auth     AuthConfig     `mapstructure:"auth"`
}

// Enabled selects trusted proxy headers. OIDC is configured separately.
type AuthConfig struct {
	OIDC        *OIDCConfig `mapstructure:"-"`
	Enabled     bool        `mapstructure:"enabled"`
	UserHeader  string      `mapstructure:"user_header"`  // default "X-Auth-Request-Email"
	NameHeader  string      `mapstructure:"name_header"`  // optional pretty name
	GroupHeader string      `mapstructure:"group_header"` // optional, comma-separated
}

type ServerConfig struct {
	Port string `mapstructure:"port"`
	Host string `mapstructure:"host"`
}

type DatabaseConfig struct {
	Path string `mapstructure:"path"`
}

type SecurityConfig struct {
	MasterKeyPath string `mapstructure:"master_key_path"`
	MasterKeyEnv  string `mapstructure:"master_key_env"`
}

type PollingConfig struct {
	SystemIntervalSeconds   int `mapstructure:"system_interval_seconds"`
	ThermalIntervalSeconds  int `mapstructure:"thermal_interval_seconds"`
	PowerIntervalSeconds    int `mapstructure:"power_interval_seconds"`
	BiosIntervalHours       int `mapstructure:"bios_interval_hours"`
	FirmwareIntervalHours   int `mapstructure:"firmware_interval_hours"`
	StorageIntervalMinutes  int `mapstructure:"storage_interval_minutes"`
	JobQueueIntervalSeconds int `mapstructure:"job_queue_interval_seconds"`
	CatalogUpdateHour       int `mapstructure:"catalog_update_hour"`
}

type DellConfig struct {
	CatalogURL string `mapstructure:"url"`
	CachePath  string `mapstructure:"cache_path"`
}

func Load() *Config {
	v := viper.New()
	v.SetConfigName("config")
	v.SetConfigType("yaml")
	v.AddConfigPath("/data")
	v.AddConfigPath(".")

	// Keep both port variables out of AutomaticEnv until validated below.
	v.SetEnvKeyReplacer(strings.NewReplacer("SERVER.PORT", "", ".", "_"))
	v.AutomaticEnv()

	setDefaults(v)

	if err := v.ReadInConfig(); err != nil {
		var missing viper.ConfigFileNotFoundError
		if !errors.As(err, &missing) {
			log.Fatal("cannot read configuration")
		}
	}

	// A misspelled auth section or an attempt to put the environment-only
	// OIDC settings in YAML must never silently select open access.
	for _, key := range v.AllKeys() {
		switch key {
		case "auth.enabled", "auth.user_header", "auth.name_header", "auth.group_header":
			continue
		}
		if key == "auth" || key == "oidc" || key == "public_url" ||
			strings.HasPrefix(key, "auth.") || strings.HasPrefix(key, "oidc.") ||
			strings.HasPrefix(key, "auth_") || strings.HasPrefix(key, "oidc_") {
			log.Fatal("unsupported authentication configuration in YAML")
		}
	}
	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		log.Fatal("invalid configuration")
	}
	var err error
	cfg.Auth.OIDC, err = parseOIDC(os.Environ(), cfg.Auth.Enabled)
	if err != nil {
		log.Fatal(err)
	}
	// Kubernetes injects SERVER_PORT=tcp://... for a Service named "server".
	for _, key := range []string{"DELL_INFRA_MANAGER_SERVER_PORT", "SERVER_PORT"} {
		port := os.Getenv(key)
		if _, err := strconv.ParseUint(port, 10, 16); err == nil {
			cfg.Server.Port = port
			break
		}
	}
	return &cfg
}

func setDefaults(v *viper.Viper) {
	v.SetDefault("server.port", "8080")
	v.SetDefault("server.host", "0.0.0.0")
	v.SetDefault("database.path", "/data/database.sqlite")
	v.SetDefault("security.master_key_path", "/data/master.key")
	v.SetDefault("polling.system_interval_seconds", 30)
	v.SetDefault("polling.thermal_interval_seconds", 60)
	v.SetDefault("polling.power_interval_seconds", 30)
	v.SetDefault("polling.bios_interval_hours", 1)
	v.SetDefault("polling.firmware_interval_hours", 6)
	v.SetDefault("polling.storage_interval_minutes", 10)
	v.SetDefault("polling.job_queue_interval_seconds", 15)
	v.SetDefault("polling.catalog_update_hour", 3)
	v.SetDefault("dell_catalog.url", "https://downloads.dell.com/catalog/Catalog.xml.gz")
	v.SetDefault("dell_catalog.cache_path", "/data/catalog.xml.gz")
	v.SetDefault("auth.enabled", false)
	v.SetDefault("auth.user_header", "X-Auth-Request-Email")
	v.SetDefault("auth.name_header", "X-Auth-Request-User")
	v.SetDefault("auth.group_header", "X-Auth-Request-Groups")
}
