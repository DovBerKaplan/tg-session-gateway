// Package config holds the environment-driven configuration for both
// gateway planes. Every knob keeps its GW_* name from the Python
// implementation so existing deployments transfer unchanged.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

func envStr(name, def string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return def
}

func envInt(name string, def int) int {
	if v, ok := os.LookupEnv(name); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return def
}

func envFloat(name string, def float64) float64 {
	if v, ok := os.LookupEnv(name); ok {
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return f
		}
	}
	return def
}

func envBool(name string, def bool) bool {
	if v, ok := os.LookupEnv(name); ok {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "yes":
			return true
		}
		return false
	}
	return def
}

// RateConfig carries the token buckets per the official Bots FAQ.
type RateConfig struct {
	PrivateRate  float64 // private chat: 1 msg/s, short burst allowed
	PrivateBurst int
	GroupRate    float64 // group: 20 msgs / 60 s
	GroupBurst   int
	GlobalRate   float64 // ~30 msgs/s for the whole bot
	GlobalBurst  int
	ReadRate     float64 // soft global bucket for reads
	PaidRate     float64 // paid broadcasts (double opt-in)
}

func DefaultRate() RateConfig {
	return RateConfig{
		PrivateRate:  envFloat("GW_PRIVATE_RATE", 1.0),
		PrivateBurst: envInt("GW_PRIVATE_BURST", 3),
		GroupRate:    envFloat("GW_GROUP_RATE", 20.0/60.0),
		GroupBurst:   envInt("GW_GROUP_BURST", 2),
		GlobalRate:   envFloat("GW_GLOBAL_RATE", 30.0),
		GlobalBurst:  envInt("GW_GLOBAL_BURST", 30),
		ReadRate:     envFloat("GW_READ_RATE", 20.0),
		PaidRate:     envFloat("GW_PAID_RATE", 1000.0),
	}
}

// PolicyConfig is the per-bot behavior when a bucket is empty.
type PolicyConfig struct {
	OnLimit               string // queue | reject
	QueueWaitTimeout      float64
	UpdateQueueMax        int
	UpdateTTLS            float64
	PaidBroadcastsEnabled bool
}

func DefaultPolicy() PolicyConfig {
	return PolicyConfig{
		OnLimit:               envStr("GW_ON_LIMIT", "queue"),
		QueueWaitTimeout:      envFloat("GW_QUEUE_WAIT_TIMEOUT", 25.0),
		UpdateQueueMax:        envInt("GW_UPDATE_QUEUE_MAX", 5000),
		UpdateTTLS:            envFloat("GW_UPDATE_TTL_S", 3600.0),
		PaidBroadcastsEnabled: envBool("GW_PAID_BROADCASTS", false),
	}
}

// StorageConfig holds DB durability + maintenance knobs.
type StorageConfig struct {
	Durability          string // normal | full
	MaintenanceInterval float64
	BackupInterval      float64
	BackupKeep          int
	AuditRetentionDays  int
}

func DefaultStorage() StorageConfig {
	return StorageConfig{
		Durability:          envStr("GW_DURABILITY", "normal"),
		MaintenanceInterval: envFloat("GW_MAINTENANCE_INTERVAL_S", 3600.0),
		BackupInterval:      envFloat("GW_BACKUP_INTERVAL_S", 86400.0),
		BackupKeep:          envInt("GW_BACKUP_KEEP", 5),
		AuditRetentionDays:  envInt("GW_AUDIT_RETENTION_DAYS", 30),
	}
}

// TypingConfig is the auto-typing boot defaults (spec §10.4).
type TypingConfig struct {
	Enabled     bool
	PrivateOnly bool
	IntervalS   float64
	TimeoutS    float64
	TimeoutText string
}

// DefaultTypingTimeoutText mirrors the Python default byte-for-byte.
const DefaultTypingTimeoutText = "Sorry, this bot is temporarily unavailable due to a problem on the provider side. Please try again later."

func DefaultTyping() TypingConfig {
	return TypingConfig{
		Enabled:     envBool("GW_TYPING_ENABLED", true),
		PrivateOnly: envBool("GW_TYPING_PRIVATE_ONLY", true),
		IntervalS:   envFloat("GW_TYPING_INTERVAL", 4.5),
		TimeoutS:    envFloat("GW_TYPING_TIMEOUT", 30.0),
		TimeoutText: envStr("GW_TYPING_TIMEOUT_TEXT", DefaultTypingTimeoutText),
	}
}

// MTProtoRate is MTProto-specific rate handling beyond the FAQ buckets.
type MTProtoRate struct {
	FloodBackoffBase  float64 // exponential multiplier per repeated offence
	SlowmodeRespect   bool
	PeerFloodCooldown float64
	SilentRate        float64
}

func DefaultMTProtoRate() MTProtoRate {
	return MTProtoRate{
		FloodBackoffBase:  envFloat("GW_FLOOD_BACKOFF_BASE", 1.5),
		SlowmodeRespect:   envBool("GW_SLOWMODE_RESPECT", true),
		PeerFloodCooldown: envFloat("GW_PEER_FLOOD_COOLDOWN", 300.0),
		SilentRate:        envFloat("GW_SILENT_RATE", 5.0),
	}
}

// BotAPI is the Bot API gateway (proxy/poller) configuration.
type BotAPI struct {
	Host     string
	Port     int
	Upstream string
	// UpstreamFallback is the preconfigured internal local Bot API URL
	// (e.g. http://telegram-bot-api:8081). Empty = no failover target.
	UpstreamFallback string
	// UpstreamKind: cloud | local | auto. local raises multipart/timeout presets.
	UpstreamKind string
	// UpstreamFailover: off | auto | prefer_local.
	UpstreamFailover string
	// UpstreamCAFile adds extra PEM CAs to the upstream TLS trust store.
	// Never disables certificate verification.
	UpstreamCAFile string
	// EnvDetect: off | auto. When auto, probes may recommend failover/presets;
	// explicit GW_* always wins over detection.
	EnvDetect string
	// PathPrefix is the consumer Bot API path prefix (default "/tgapi").
	// Empty or "none" mounts bare /bot<TOKEN>/… and /file/bot… routes.
	PathPrefix string
	// LocalFilesDir (GW_LOCAL_FILES_DIR) is the directory shared with a
	// local Bot API upstream. /file/ serves absolute file_path values from
	// disk only when they live in the calling bot's own directory there.
	// Empty = always ask the upstream.
	LocalFilesDir string
	// MaxMultipartMB caps multipart uploads (cloud default 64; local 2048).
	MaxMultipartMB int
	// UpstreamTimeoutS is the HTTP client timeout for upstream calls.
	UpstreamTimeoutS int
	// Pprof (GW_PPROF=1) mounts net/http/pprof on the ADMIN listener
	// only, behind the admin secret. Default off: profiling endpoints
	// are an operator tool, not a public surface.
	Pprof bool
	// OTELEndpoint (GW_OTEL_ENDPOINT) enables OTLP/HTTP tracing; empty
	// = no-op tracer (zero overhead).
	OTELEndpoint string
	// AdminPort > 0 splits the admin surface (/admin/*, /metrics) onto
	// a second listener; 0 keeps the classic single-port layout.
	AdminPort int

	AdminSecret string
	AppSecret   string

	DataDir   string
	FernetKey string // empty → load from data dir / generate (with warning)

	PollTimeout        int
	PollBackoffMax     float64
	PushHealthInterval float64

	Rate    RateConfig
	Policy  PolicyConfig
	Typing  TypingConfig
	Storage StorageConfig
}

// NormalizePathPrefix returns "" for bare routes (GW_PATH_PREFIX=none), or a
// leading-slash prefix without a trailing slash (e.g. "/tgapi").
// Empty string (unset / zero-value config) means the classic default "/tgapi".
func NormalizePathPrefix(p string) string {
	p = strings.TrimSpace(p)
	if strings.EqualFold(p, "none") {
		return ""
	}
	if p == "" {
		return "/tgapi"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return strings.TrimRight(p, "/")
}

// ApplyLocalPreset raises size/time envelopes for a local Bot API upstream.
// Explicit MaxMultipartMB / UpstreamTimeoutS already above defaults are kept.
func (c *BotAPI) ApplyLocalPreset() {
	c.UpstreamKind = "local"
	if c.MaxMultipartMB < 2048 {
		c.MaxMultipartMB = 2048
	}
	if c.UpstreamTimeoutS < 3600 {
		c.UpstreamTimeoutS = 3600
	}
}

// EffectiveKind returns cloud or local after resolving "auto".
func (c *BotAPI) EffectiveKind() string {
	k := strings.ToLower(strings.TrimSpace(c.UpstreamKind))
	if k == "local" {
		return "local"
	}
	if k == "auto" {
		u := strings.ToLower(c.Upstream)
		// Recognise the companion service name; do not treat every http://
		// upstream (fakes, corporate proxies) as local.
		if strings.Contains(u, "telegram-bot-api") {
			return "local"
		}
	}
	return "cloud"
}

func BotAPIFromEnv() BotAPI {
	kind := envStr("GW_UPSTREAM_KIND", "auto")
	maxMB := envInt("GW_MAX_MULTIPART_MB", 64)
	timeoutS := envInt("GW_UPSTREAM_TIMEOUT_S", 60)
	cfg := BotAPI{
		Host:               envStr("GW_HOST", "0.0.0.0"),
		Port:               envInt("GW_PORT", 8080),
		Pprof:              envBool("GW_PPROF", false),
		OTELEndpoint:       envStr("GW_OTEL_ENDPOINT", ""),
		AdminPort:          envInt("GW_ADMIN_PORT", 0),
		Upstream:           envStr("GW_UPSTREAM", "https://api.telegram.org"),
		UpstreamFallback:   envStr("GW_UPSTREAM_FALLBACK", ""),
		UpstreamKind:       kind,
		UpstreamFailover:   envStr("GW_UPSTREAM_FAILOVER", "off"),
		UpstreamCAFile:     envStr("GW_UPSTREAM_CA_FILE", ""),
		EnvDetect:          envStr("GW_ENV_DETECT", "off"),
		PathPrefix:         NormalizePathPrefix(envStr("GW_PATH_PREFIX", "")),
		LocalFilesDir:      envStr("GW_LOCAL_FILES_DIR", "/var/lib/telegram-bot-api"),
		MaxMultipartMB:     maxMB,
		UpstreamTimeoutS:   timeoutS,
		AdminSecret:        envStr("GW_ADMIN_SECRET", ""),
		AppSecret:          envStr("GW_APP_SECRET", ""),
		DataDir:            envStr("GW_DATA_DIR", "/data"),
		FernetKey:          envStr("GW_FERNET_KEY", ""),
		PollTimeout:        envInt("GW_POLL_TIMEOUT", 25),
		PollBackoffMax:     envFloat("GW_POLL_BACKOFF_MAX", 30.0),
		PushHealthInterval: envFloat("GW_PUSH_HEALTH_INTERVAL", 60.0),
		Rate:               DefaultRate(),
		Policy:             DefaultPolicy(),
		Typing:             DefaultTyping(),
		Storage:            DefaultStorage(),
	}
	if cfg.EffectiveKind() == "local" {
		cfg.ApplyLocalPreset()
		// Restore explicit overrides if the operator set them.
		if _, ok := os.LookupEnv("GW_MAX_MULTIPART_MB"); ok {
			cfg.MaxMultipartMB = maxMB
		}
		if _, ok := os.LookupEnv("GW_UPSTREAM_TIMEOUT_S"); ok {
			cfg.UpstreamTimeoutS = timeoutS
		}
	}
	return cfg
}

// MTProto is the MTProto sidecar configuration.
type MTProto struct {
	Host   string
	Port   int
	WSAddr string // informational: GW_WS_PORT kept for compatibility
	// Pprof (GW_PPROF=1) mounts net/http/pprof on the ADMIN listener
	// only, behind the admin secret. Default off.
	Pprof bool
	// OTELEndpoint (GW_OTEL_ENDPOINT) enables OTLP/HTTP tracing; empty
	// = no-op tracer (zero overhead).
	OTELEndpoint string
	// AdminPort > 0 splits the admin surface (/v1/admin/*, /metrics)
	// onto a second listener; 0 keeps the classic single-port layout.
	AdminPort int

	AdminSecret string
	AppSecret   string

	DataDir   string
	FernetKey string

	APIID   int
	APIHash string

	SessionDir string
	BackupsDir string

	LockBackend string // "file" (redis removed: K8s StatefulSet + RWO PVC own single ownership)

	MaxSessions     int
	ConsumerTimeout float64

	// LegacyAppSecret keeps the shared GW_APP_SECRET bearer working as a
	// full-access caller while clients migrate to per-client tokens
	// (GW_LEGACY_APP_SECRET=off to refuse it).
	LegacyAppSecret bool

	MetricsEnabled bool

	Rate    RateConfig
	MTRate  MTProtoRate
	Policy  PolicyConfig
	Storage StorageConfig
}

func MTProtoFromEnv() MTProto {
	dataDir := envStr("GW_DATA_DIR", "/data")
	cfg := MTProto{
		Host:            envStr("GW_HOST", "0.0.0.0"),
		Port:            envInt("GW_PORT", 8080),
		Pprof:           envBool("GW_PPROF", false),
		OTELEndpoint:    envStr("GW_OTEL_ENDPOINT", ""),
		AdminPort:       envInt("GW_ADMIN_PORT", 0),
		AdminSecret:     envStr("GW_ADMIN_SECRET", ""),
		AppSecret:       envStr("GW_APP_SECRET", ""),
		DataDir:         dataDir,
		FernetKey:       envStr("GW_FERNET_KEY", ""),
		APIID:           envInt("GW_API_ID", 0),
		APIHash:         envStr("GW_API_HASH", ""),
		LockBackend:     envStr("GW_LOCK_BACKEND", "file"),
		MaxSessions:     envInt("GW_MAX_SESSIONS", 50),
		ConsumerTimeout: envFloat("GW_CONSUMER_TIMEOUT", 120.0),
		LegacyAppSecret: envBool("GW_LEGACY_APP_SECRET", true),
		MetricsEnabled:  envBool("GW_METRICS", true),
		Rate:            DefaultRate(),
		MTRate:          DefaultMTProtoRate(),
		Policy:          DefaultPolicy(),
		Storage:         DefaultStorage(),
	}
	cfg.SessionDir = dataDir + "/sessions"
	cfg.BackupsDir = dataDir + "/backups"
	return cfg
}

func (c *BotAPI) BackupsDir() string { return c.DataDir + "/backups" }

func (c *BotAPI) Validate() error {
	var missing []string
	if c.AdminSecret == "" {
		missing = append(missing, "GW_ADMIN_SECRET")
	}
	if c.AppSecret == "" {
		missing = append(missing, "GW_APP_SECRET")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required env: %s", strings.Join(missing, ", "))
	}
	return validatePolicyStorage(c.Policy, c.Storage)
}

func (c *MTProto) Validate() error {
	var missing []string
	if c.AdminSecret == "" {
		missing = append(missing, "GW_ADMIN_SECRET")
	}
	if c.AppSecret == "" {
		missing = append(missing, "GW_APP_SECRET")
	}
	if c.APIID == 0 {
		missing = append(missing, "GW_API_ID")
	}
	if c.APIHash == "" {
		missing = append(missing, "GW_API_HASH")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required env: %s", strings.Join(missing, ", "))
	}
	return validatePolicyStorage(c.Policy, c.Storage)
}

func validatePolicyStorage(p PolicyConfig, s StorageConfig) error {
	if p.OnLimit != "queue" && p.OnLimit != "reject" {
		return fmt.Errorf("GW_ON_LIMIT must be 'queue' or 'reject'")
	}
	if s.Durability != "normal" && s.Durability != "full" {
		return fmt.Errorf("GW_DURABILITY must be 'normal' or 'full'")
	}
	return nil
}
