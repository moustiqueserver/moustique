package main

import (
	"fmt"
	"io/ioutil"
	"time"

	"gopkg.in/yaml.v2"
)

// Config represents the application configuration
type Config struct {
	Server       ServerConfig       `yaml:"server"`
	Database     DatabaseConfig     `yaml:"database"`
	Logging      LoggingConfig      `yaml:"logging"`
	Security     SecurityConfig     `yaml:"security"`
	Lightning    LightningConfig    `yaml:"lightning"`
	SystemEvents SystemEventsConfig `yaml:"system_events"`
}

// SystemEventsConfig represents configuration for system event publishing
type SystemEventsConfig struct {
	Enabled  bool   `yaml:"enabled"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

// ServerConfig represents server configuration
type ServerConfig struct {
	Port           int           `yaml:"port"`
	MQTTPort       int           `yaml:"mqtt_port"`        // MQTT listener port, 0 = disabled
	LandingPort    *int          `yaml:"landing_port"`     // Landing page port: nil/not set = 80, 0 = disabled, >0 = custom port
	Timeout        time.Duration `yaml:"timeout"`
	AllowPublic    *bool         `yaml:"allow_public"` // Pointer to detect if set
	MaxRequestSize int64         `yaml:"max_request_size"` // in bytes, 0 = unlimited
	// ClientInactiveTimeout: an HTTP client that hasn't done PICKUP for this
	// long is kicked (subscriptions and queued messages dropped). 0 = 15m.
	ClientInactiveTimeout time.Duration `yaml:"client_inactive_timeout"`
	// LongPollMaxWait caps PICKUP's optional wait parameter (whole seconds).
	// 0 or unset = long-poll off: wait is ignored and PICKUP answers at once.
	LongPollMaxWait time.Duration `yaml:"long_poll_max_wait"`
}

// DatabaseConfig represents database configuration
type DatabaseConfig struct {
	Path string `yaml:"path"`
}

// LoggingConfig represents logging configuration
type LoggingConfig struct {
	Level     string `yaml:"level"`
	Directory string `yaml:"directory"` // directory for log files
}

// SecurityConfig represents security configuration
type SecurityConfig struct {
	AllowedPeers       []string `yaml:"allowed_peers"`
	BlockedPeers       []string `yaml:"blocked_peers"`
	MaxTopicLength     int      `yaml:"max_topic_length"`     // max length for topic names
	MaxMessageSize     int64    `yaml:"max_message_size"`     // max size for messages in bytes
	DefaultRateLimit   int      `yaml:"default_rate_limit"`   // requests per minute, 0 = unlimited
	Fail2banJail       string   `yaml:"fail2ban_jail"`        // fail2ban jail name, empty = disabled
	Fail2banLevel      string   `yaml:"fail2ban_level"`       // strict, normal, relaxed, minimal

	// NeverBanNetworks/NeverBanIPsFile: addresses RecordInvalidRequest
	// (broker.go) and recordLandingInvalidRequest (landing_server.go) must
	// never hand to `fail2ban-client set <jail> banip`, no matter how many
	// invalid requests they generate. This has to be enforced here, not via
	// fail2ban's own ignoreip: "set banip" is fail2ban's manual/admin ban
	// API, and it does not consult ignoreip at all (only the log-filter
	// path and the startup ban-database restore do) — verified against
	// fail2ban 0.11.2's actions.py. Defaults to the same whitelist already
	// used for the fail2ban ignoreip config on the box this normally runs
	// on (rostock's /etc/fail2ban/jail.d/zz-ignoreip.local) if left unset.
	NeverBanNetworks []string `yaml:"never_ban_networks"`
	// NeverBanIPsFile: optional newline-delimited file of additional single
	// IPs to exempt, re-read fresh on every check since it's tiny — meant
	// to point at SceneryGo's NODE_IP_TRACKER output (see
	// services/nodeiptracker in the SceneryGo repo), which keeps the
	// *current* external IP of each of our own other nodes, so "never ban
	// our other nodes" stays correct as those IPs change rather than
	// needing a static, manually-updated entry here.
	NeverBanIPsFile string `yaml:"never_ban_ips_file"`

	// AuthWhitelistTTL: how long an IP stays exempt from banning after its
	// last successful authentication (ValidateUser succeeding for any
	// endpoint — SUBSCRIBE, POST, PUTVAL, ... — in server.go's
	// handleRequest), refreshed on every successful auth. Proving you know
	// a real username/password is itself a strong "not an attacker" signal,
	// so an actively-used, correctly-authenticated IP is exempted
	// dynamically without needing to appear in NeverBanNetworks/
	// NeverBanIPsFile at all. Defaults to 24h if left unset (zero). Set to
	// a negative duration to disable this dynamic exemption entirely — the
	// static NeverBanNetworks/NeverBanIPsFile sources still apply.
	AuthWhitelistTTL time.Duration `yaml:"auth_whitelist_ttl"`
}

// LightningConfig represents Lightning Network configuration from YAML
type LightningConfig struct {
	Enabled          bool             `yaml:"enabled"`
	Provider         string           `yaml:"provider"`           // "opennode" or "lnbits"
	APIKeyEnv        string           `yaml:"api_key_env"`        // environment variable name
	WebhookSecretEnv string           `yaml:"webhook_secret_env"` // environment variable name
	WebhookURL       string           `yaml:"webhook_url"`        // Public webhook URL
	LNBitsURL        string           `yaml:"lnbits_url"`         // LNBits server URL (for provider=lnbits)
	Pricing          map[string]PricingTier `yaml:"pricing"`
}

// PricingTier represents a pricing tier
type PricingTier struct {
	Credits int64 `yaml:"credits"`
	Sats    int64 `yaml:"sats"`
}

// LoadConfig loads configuration from a YAML file
func LoadConfig(path string) (*Config, error) {
	data, err := ioutil.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	var config Config
	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("failed to parse config: %w", err)
	}

	// Set defaults
	if config.Server.Port == 0 {
		config.Server.Port = 33334
	}
	// Landing port defaults to 80 if not set
	// To disable landing server, explicitly set landing_port: 0 in config
	if config.Server.LandingPort == nil {
		defaultPort := 80
		config.Server.LandingPort = &defaultPort
	}
	// MQTT port defaults to 1883 if not explicitly set to 0
	// To disable MQTT, explicitly set mqtt_port: 0 in config
	if config.Server.Timeout == 0 {
		config.Server.Timeout = 30 * time.Second
	}
	if config.Server.AllowPublic == nil {
		defaultVal := false
		config.Server.AllowPublic = &defaultVal
	}
	if config.Server.MaxRequestSize == 0 {
		config.Server.MaxRequestSize = 10 * 1024 * 1024 // 10MB default
	}
	if config.Database.Path == "" {
		config.Database.Path = "./data"
	}
	if config.Logging.Level == "" {
		config.Logging.Level = "info"
	}
	if config.Logging.Directory == "" {
		config.Logging.Directory = "/var/log/moustique"
	}
	if config.Security.MaxTopicLength == 0 {
		config.Security.MaxTopicLength = 256
	}
	if config.Security.MaxMessageSize == 0 {
		config.Security.MaxMessageSize = 1 * 1024 * 1024 // 1MB default
	}
	if config.Security.DefaultRateLimit == 0 {
		config.Security.DefaultRateLimit = 1000 // 1000 req/min default
	}
	if config.Security.Fail2banJail == "" {
		config.Security.Fail2banJail = "moustique"
	}
	if config.Security.Fail2banLevel == "" {
		config.Security.Fail2banLevel = "normal"
	}
	if len(config.Security.NeverBanNetworks) == 0 {
		// Mirrors /etc/fail2ban/jail.d/zz-ignoreip.local on rostock: same
		// five entries (localhost, home LAN, external uplink, wireguard VPN,
		// the fixed external address) — keep the two lists in sync by
		// convention (they're separate processes, no shared code), see
		// this field's doc comment in SecurityConfig.
		config.Security.NeverBanNetworks = []string{
			"127.0.0.1/8",
			"192.168.1.0/24",
			"195.67.22.0/24",
			"10.7.0.0/24",
			"178.174.128.24/32",
		}
	}
	if config.Security.AuthWhitelistTTL == 0 {
		config.Security.AuthWhitelistTTL = 24 * time.Hour
	}

	return &config, nil
}

// GenerateDefaultConfig generates a default configuration file
func GenerateDefaultConfig(path string) error {
	defaultAllowPublic := false
	defaultLandingPort := 80
	config := Config{
		Server: ServerConfig{
			Port:           33334,
			LandingPort:    &defaultLandingPort,
			Timeout:        30 * time.Second,
			AllowPublic:    &defaultAllowPublic,
			MaxRequestSize: 10 * 1024 * 1024, // 10MB
		},
		Database: DatabaseConfig{
			Path: "./data",
		},
		Logging: LoggingConfig{
			Level:     "info",
			Directory: "/var/log/moustique",
		},
		Security: SecurityConfig{
			AllowedPeers: []string{
				"172.16.0.0/12",
				"192.168.0.0/16",
			},
			BlockedPeers:       []string{},
			MaxTopicLength:     256,
			MaxMessageSize:     1 * 1024 * 1024, // 1MB
			DefaultRateLimit:   1000,            // 1000 requests per minute
			Fail2banJail:       "moustique",
			Fail2banLevel:      "normal", // strict, normal, relaxed, minimal
			NeverBanNetworks: []string{
				"127.0.0.1/8",
				"192.168.1.0/24",
				"195.67.22.0/24",
				"10.7.0.0/24",
				"178.174.128.24/32",
			},
			// NeverBanIPsFile: point this at SceneryGo's NODE_IP_TRACKER
			// output file if you want our other nodes' changing external
			// IPs exempted too, e.g. "/home/mikael/kod/Applications/SceneryGo/trusted-ips.txt"
			NeverBanIPsFile: "",
			// Any IP that successfully authenticates stays exempt from
			// banning for 24h after its last successful auth.
			AuthWhitelistTTL: 24 * time.Hour,
		},
		SystemEvents: SystemEventsConfig{
			Enabled:  false,
			Username: "",
			Password: "",
		},
	}

	data, err := yaml.Marshal(&config)
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}

	if err := ioutil.WriteFile(path, data, 0644); err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}

	return nil
}
