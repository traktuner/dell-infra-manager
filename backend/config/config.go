package config

import (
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

// AuthConfig wires the app to a reverse proxy that has already authenticated
// the request (Traefik forward-auth, oauth2-proxy, Cloudflare Access, etc.).
// We trust the upstream's identity headers and never do auth ourselves.
type AuthConfig struct {
	Enabled     bool   `mapstructure:"enabled"`      // false = open access (dev mode)
	UserHeader  string `mapstructure:"user_header"`  // default "X-Auth-Request-Email"
	NameHeader  string `mapstructure:"name_header"`  // optional pretty name
	GroupHeader string `mapstructure:"group_header"` // optional, comma-separated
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

	v.SetEnvKeyReplacer(strings.NewReplacer("SERVER.PORT", "DELL_INFRA_MANAGER_SERVER_PORT", ".", "_"))
	v.AutomaticEnv()

	setDefaults(v)

	if err := v.ReadInConfig(); err != nil {
		log.Printf("config file not found, using defaults: %v", err)
	}

	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		log.Fatalf("failed to unmarshal config: %v", err)
	}
	// Kubernetes injects SERVER_PORT=tcp://... for a Service named "server".
	// Keep accepting a legacy numeric override without treating service links as ports.
	if os.Getenv("DELL_INFRA_MANAGER_SERVER_PORT") == "" {
		if port := os.Getenv("SERVER_PORT"); port != "" {
			if _, err := strconv.ParseUint(port, 10, 16); err == nil {
				cfg.Server.Port = port
			}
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
