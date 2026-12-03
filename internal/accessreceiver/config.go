package accessreceiver

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

// Default limits and settings.
const (
	DefaultMaxBodyBytes          = 4 << 20
	DefaultMaxStreams            = 100
	DefaultMaxEntries            = 5000
	DefaultMaxLineBytes          = 8 << 10
	DefaultNodeLabel             = "node_id"
	DefaultWriteTimeout          = 15 * time.Second
	DefaultQueryTimeout          = 20 * time.Second
	DefaultDialTimeout           = 5 * time.Second
	DefaultMaxOpenConns          = 10
	DefaultEventRetentionDays    = 90
	DefaultDeliveryRetentionDays = 7
	MaxRetentionDays             = 10950 // 30 years; TTLs use DateTime, which ends in 2106
	minTokenLength               = 16
	maxNodeIDLength              = 64
)

var nodeIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`)

// Config is the service configuration. It is read from the same YAML document
// as the Butterfly Core settings (store, log, server.http.addr, ...), under the
// top-level key "access". The HTTP listen address is Butterfly's
// server.http.addr (or $PORT).
type Config struct {
	Access Settings `yaml:"access"`

	// Resolved by Validate.
	ingestToken string
	queryToken  string
	logLocation *time.Location
}

// Print implements Butterfly's app.AppConfig. It intentionally prints nothing:
// the configuration holds credentials.
func (c *Config) Print() {}

// Settings are the service settings.
type Settings struct {
	// IngestTokenEnv / QueryTokenEnv name the environment variables holding the
	// two distinct bearer tokens (>= 16 bytes each).
	IngestTokenEnv string `yaml:"ingest_token_env"`
	QueryTokenEnv  string `yaml:"query_token_env"`

	// Request limits.
	MaxBodyBytes int64 `yaml:"max_body_bytes"`
	MaxStreams   int   `yaml:"max_streams"`
	MaxEntries   int   `yaml:"max_entries"`
	MaxLineBytes int   `yaml:"max_line_bytes"`

	Node NodeSettings `yaml:"node"`

	// LogTimezone is the IANA zone used to interpret V2Fly's zone-less
	// timestamps (default UTC).
	LogTimezone string `yaml:"log_timezone"`

	ClickHouse ClickHouseSettings `yaml:"clickhouse"`
}

// NodeSettings configures how a Loki stream is mapped to a MU node id.
type NodeSettings struct {
	// Label is the trusted stream label that identifies the node
	// (default "node_id").
	Label string `yaml:"label"`
	// Map is the explicit label value -> node id mapping (required). A stream
	// whose label value is not listed is rejected, so an unknown or spoofed
	// node never reaches storage.
	Map map[string]string `yaml:"map"`
}

// ClickHouseSettings configures storage.
type ClickHouseSettings struct {
	Addr        []string      `yaml:"addr"`
	Database    string        `yaml:"database"`
	Username    string        `yaml:"username"`
	PasswordEnv string        `yaml:"password_env"`
	Secure      bool          `yaml:"secure"`
	DialTimeout time.Duration `yaml:"dial_timeout"`
	// WriteTimeout bounds one ingest (lookup + inserts); QueryTimeout bounds
	// one statistics query (also sent as ClickHouse max_execution_time).
	WriteTimeout time.Duration `yaml:"write_timeout"`
	QueryTimeout time.Duration `yaml:"query_timeout"`
	MaxOpenConns int           `yaml:"max_open_conns"`
	// AutoCreateSchema applies the embedded DDL at startup (CREATE ... IF NOT
	// EXISTS). Leave false when the schema is managed by operators.
	AutoCreateSchema bool `yaml:"auto_create_schema"`
	// EventRetentionDays / DeliveryRetentionDays are the TTLs written by
	// AutoCreateSchema. The delivery (idempotency) retention must exceed the
	// Loki Gateway's longest retry window.
	EventRetentionDays    int `yaml:"event_retention_days"`
	DeliveryRetentionDays int `yaml:"delivery_retention_days"`
}

// Validate applies defaults, resolves the tokens from the environment and
// checks the configuration. Butterfly calls it before the app starts.
func (c *Config) Validate() error {
	return c.resolve(os.Getenv)
}

func (c *Config) resolve(getenv func(string) string) error {
	s := &c.Access
	s.applyDefaults()

	if s.IngestTokenEnv == "" || s.QueryTokenEnv == "" {
		return errors.New("access.ingest_token_env and access.query_token_env are required")
	}
	c.ingestToken = getenv(s.IngestTokenEnv)
	c.queryToken = getenv(s.QueryTokenEnv)
	for name, tok := range map[string]string{s.IngestTokenEnv: c.ingestToken, s.QueryTokenEnv: c.queryToken} {
		if len(tok) < minTokenLength {
			return fmt.Errorf("environment variable %s must hold a token of at least %d bytes", name, minTokenLength)
		}
	}
	if c.ingestToken == c.queryToken {
		return errors.New("the ingest token and the query token must be different")
	}

	if s.MaxBodyBytes <= 0 || s.MaxStreams <= 0 || s.MaxEntries <= 0 || s.MaxLineBytes <= 0 {
		return errors.New("access request limits must be positive")
	}
	loc, err := time.LoadLocation(s.LogTimezone)
	if err != nil {
		return fmt.Errorf("access.log_timezone %q: %w", s.LogTimezone, err)
	}
	c.logLocation = loc

	if err := s.Node.validate(); err != nil {
		return err
	}
	return s.ClickHouse.validate()
}

func (s *Settings) applyDefaults() {
	if s.MaxBodyBytes == 0 {
		s.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if s.MaxStreams == 0 {
		s.MaxStreams = DefaultMaxStreams
	}
	if s.MaxEntries == 0 {
		s.MaxEntries = DefaultMaxEntries
	}
	if s.MaxLineBytes == 0 {
		s.MaxLineBytes = DefaultMaxLineBytes
	}
	if s.LogTimezone == "" {
		s.LogTimezone = "UTC"
	}
	if s.Node.Label == "" {
		s.Node.Label = DefaultNodeLabel
	}
	ch := &s.ClickHouse
	if ch.DialTimeout == 0 {
		ch.DialTimeout = DefaultDialTimeout
	}
	if ch.WriteTimeout == 0 {
		ch.WriteTimeout = DefaultWriteTimeout
	}
	if ch.QueryTimeout == 0 {
		ch.QueryTimeout = DefaultQueryTimeout
	}
	if ch.MaxOpenConns == 0 {
		ch.MaxOpenConns = DefaultMaxOpenConns
	}
	if ch.Database == "" {
		ch.Database = "default"
	}
	if ch.EventRetentionDays == 0 {
		ch.EventRetentionDays = DefaultEventRetentionDays
	}
	if ch.DeliveryRetentionDays == 0 {
		ch.DeliveryRetentionDays = DefaultDeliveryRetentionDays
	}
}

func (n NodeSettings) validate() error {
	if len(n.Map) == 0 {
		return errors.New("access.node.map is required: list every trusted label value and its node id")
	}
	for value, id := range n.Map {
		if strings.TrimSpace(value) == "" || !validNodeID(id) {
			return fmt.Errorf("access.node.map: invalid entry %q -> %q", value, id)
		}
	}
	return nil
}

func validNodeID(id string) bool {
	return len(id) <= maxNodeIDLength && nodeIDPattern.MatchString(id)
}

func (ch ClickHouseSettings) validate() error {
	if len(ch.Addr) == 0 {
		return errors.New("access.clickhouse.addr is required")
	}
	if ch.WriteTimeout < 0 || ch.QueryTimeout < 0 || ch.DialTimeout < 0 || ch.MaxOpenConns < 0 {
		return errors.New("access.clickhouse timeouts and pool size must not be negative")
	}
	for _, days := range []int{ch.EventRetentionDays, ch.DeliveryRetentionDays} {
		if days < 1 || days > MaxRetentionDays {
			return fmt.Errorf("access.clickhouse retention days must be between 1 and %d", MaxRetentionDays)
		}
	}
	return nil
}

// IngestToken and QueryToken return the resolved bearer tokens.
func (c *Config) IngestToken() string { return c.ingestToken }

// QueryToken returns the resolved query bearer token.
func (c *Config) QueryToken() string { return c.queryToken }

// LogLocation returns the resolved log time zone.
func (c *Config) LogLocation() *time.Location { return c.logLocation }
