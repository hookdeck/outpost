package config

import (
	"fmt"
	"strings"
	"time"

	destregistrydefault "github.com/hookdeck/outpost/internal/destregistry/providers"
	"github.com/hookdeck/outpost/internal/destregistry/providers/destwebhook"
	"github.com/hookdeck/outpost/internal/version"
)

// DestinationsConfig is the main configuration for all destination types
type DestinationsConfig struct {
	MetadataPath                string                          `yaml:"metadata_path" env:"DESTINATIONS_METADATA_PATH" desc:"Path to the directory containing custom destination type definitions." required:"N"`
	IncludeMillisecondTimestamp bool                            `yaml:"include_millisecond_timestamp" env:"DESTINATIONS_INCLUDE_MILLISECOND_TIMESTAMP" desc:"If true, includes a 'timestamp-ms' field with millisecond precision in destination metadata. Useful for load testing and debugging." required:"N"`
	ProxyURL                    string                          `yaml:"proxy_url" env:"DESTINATIONS_PROXY_URL" desc:"HTTP CONNECT forward proxy for destination connections, e.g. 'http://user:pass@proxy:10000'. Multiple whitespace-separated URLs are tunneled in order, nearest first. Applies to webhook, RabbitMQ, Kafka and mcp destinations; other types connect directly. The proxy must refuse private addresses itself. DESTINATIONS_WEBHOOK_PROXY_URL, when set, takes precedence for webhooks; webhooks can't opt out while this is set." required:"N"`
	PrivateAddressAllowlist     []string                        `yaml:"private_address_allowlist" env:"DESTINATIONS_PRIVATE_ADDRESS_ALLOWLIST" envSeparator:"," desc:"Comma-separated IP addresses and CIDR ranges that destinations may still reach while DESTINATIONS_BLOCK_PRIVATE_ADDRESSES is on; mcp destinations always apply it (in YAML, a list). 'localhost' stands for 127.0.0.0/8 and ::1. Host names, /0 ranges and ranges with host bits set fail startup, also while blocking is off." required:"N"`
	BlockPrivateAddresses       bool                            `yaml:"block_private_addresses" env:"DESTINATIONS_BLOCK_PRIVATE_ADDRESSES" desc:"Currently applies to webhook destinations. If true, destinations connect only to publicly routable addresses (IANA special-purpose registries) or to addresses in DESTINATIONS_PRIVATE_ADDRESS_ALLOWLIST. URLs are checked on create/update and on every direct connection. Host names are resolved as given, without DNS search domains. With a forward proxy (DESTINATIONS_PROXY_URL), only the create/update check applies, since the proxy resolves and connects to the target; configure the proxy to refuse private addresses. HTTP_PROXY/HTTPS_PROXY are ignored for destinations while this is on (a warning is logged at startup). Defaults to false." required:"N"`
	AllowCustomEndpoints        bool                            `yaml:"allow_custom_endpoints" env:"DESTINATIONS_ALLOW_CUSTOM_ENDPOINTS" desc:"If true, aws_eventbridge, aws_kinesis, aws_s3, aws_sqs and gcp_pubsub destinations may set 'endpoint' (and aws_sqs a non-AWS 'queue_url'), which sends events to a server the destination owner chooses instead of the cloud service (emulators such as LocalStack and the Pub/Sub emulator). gcp_pubsub connects to it without TLS or authentication. Leave off when people outside your organization create destinations. When false, such a destination is rejected on create/update and its deliveries fail. Defaults to false." required:"N"`
	Webhook                     DestinationWebhookConfig        `yaml:"webhook" desc:"Configuration specific to webhook destinations."`
	AWSKinesis                  DestinationAWSKinesisConfig     `yaml:"aws_kinesis" desc:"Configuration specific to AWS Kinesis destinations."`
	AWSEventBridge              DestinationAWSEventBridgeConfig `yaml:"aws_eventbridge" desc:"Configuration specific to AWS EventBridge destinations."`
}

func (c *DestinationsConfig) ToConfig(cfg *Config) destregistrydefault.RegisterDefaultDestinationOptions {
	userAgent := cfg.HTTPUserAgent
	if userAgent == "" {
		userAgent = fmt.Sprintf("Outpost/%s", version.Version())
	}

	webhook := c.Webhook.toConfig()
	if strings.TrimSpace(webhook.ProxyURL) == "" {
		webhook.ProxyURL = c.ProxyURL
	}
	if c.Webhook.RetryAfterMaxSeconds == 0 {
		webhook.RetryAfterMax = cfg.longestRetryDelay()
	}

	return destregistrydefault.RegisterDefaultDestinationOptions{
		UserAgent:                   userAgent,
		IncludeMillisecondTimestamp: c.IncludeMillisecondTimestamp,
		ProxyURL:                    c.ProxyURL,
		Webhook:                     webhook,
		BlockPrivateAddresses:       c.BlockPrivateAddresses,
		PrivateAddressAllowlist:     c.PrivateAddressAllowlist,
		AllowCustomEndpoints:        c.AllowCustomEndpoints,
		AWSKinesis:                  c.AWSKinesis.toConfig(),
		AWSEventBridge:              c.AWSEventBridge.toConfig(),
		DeliveryMaxConcurrency:      cfg.DeliveryMaxConcurrency,
	}
}

// DefaultWebhookMaxResponseBodyBytes is the default cap on the destination
// response body stored on a delivery attempt: 128 KiB.
//
// The attempt log (event + attempt, response body included) is published to the
// configured message queue, so it must fit that queue's per-message limit. The
// strictest limits among supported queues are 256 KiB (SQS default queue
// attribute) and 256 KB (Azure Service Bus standard tier); Pub/Sub (10 MB) and
// RabbitMQ (16 MiB default) allow far more. We considered deriving the default
// per queue, but for three of the four the real limit is deployment-side config
// we can't see (SQS queue attribute, Azure tier, RabbitMQ server setting), so a
// single conservative value keeps it simple: half the 256 KiB floor, leaving the
// other half for the event payload and envelope. Webhook responses are typically
// small acknowledgments, so 128 KiB should be far more than any well-behaved
// destination returns.
const DefaultWebhookMaxResponseBodyBytes = 131072

// Webhook configuration
type DestinationWebhookConfig struct {
	// ProxyURL may contain authentication credentials (e.g., http://user:pass@proxy:8080)
	// and should be treated as sensitive.
	// TODO: Implement sensitive value handling - https://github.com/hookdeck/outpost/issues/480
	Mode         string `yaml:"mode" env:"DESTINATIONS_WEBHOOK_MODE" desc:"Webhook mode: 'default' or 'standard'. 'standard' uses the Standard Webhooks format and ignores the options marked default-only. Defaults to 'default'." required:"N"`
	ProxyURL     string `yaml:"proxy_url" env:"DESTINATIONS_WEBHOOK_PROXY_URL" desc:"Deprecated: use DESTINATIONS_PROXY_URL. Forward proxy for outgoing webhook requests (HTTP or HTTPS, basic auth supported). Multiple whitespace-separated URLs are tunneled in order. When set, it overrides DESTINATIONS_PROXY_URL for webhooks." required:"N"`
	HeaderPrefix string `yaml:"header_prefix" env:"DESTINATIONS_WEBHOOK_HEADER_PREFIX" desc:"Prefix for metadata headers added to webhook requests. Defaults to 'x-outpost-' in 'default' mode and 'webhook-' in 'standard' mode. Set to whitespace (e.g. ' ') to disable the prefix entirely." required:"N"`

	// Header name configs. Each is three-state: unset uses the default
	// '<prefix>' + key, an explicit value pins that exact header name, and an
	// empty string disables the header entirely.
	EventIDHeaderName   OptionalString `yaml:"event_id_header_name" env:"DESTINATIONS_WEBHOOK_EVENT_ID_HEADER_NAME" desc:"Complete name of the event ID header. Unset uses the default '<prefix>event-id'; an explicit value pins that exact name; an empty string disables the header. Only applies to 'default' mode." required:"N"`
	SignatureHeaderName OptionalString `yaml:"signature_header_name" env:"DESTINATIONS_WEBHOOK_SIGNATURE_HEADER_NAME" desc:"Complete name of the signature header. Unset uses the default '<prefix>signature'; an explicit value pins that exact name; an empty string disables the header. Only applies to 'default' mode." required:"N"`
	TimestampHeaderName OptionalString `yaml:"timestamp_header_name" env:"DESTINATIONS_WEBHOOK_TIMESTAMP_HEADER_NAME" desc:"Complete name of the timestamp header. Unset uses the default '<prefix>timestamp'; an explicit value pins that exact name; an empty string disables the header. Only applies to 'default' mode." required:"N"`
	TopicHeaderName     OptionalString `yaml:"topic_header_name" env:"DESTINATIONS_WEBHOOK_TOPIC_HEADER_NAME" desc:"Complete name of the topic header. Unset uses the default '<prefix>topic'; an explicit value pins that exact name; an empty string disables the header." required:"N"`

	// Deprecated: replaced by the *_HEADER_NAME configs above. Setting one of
	// these to true still disables the corresponding header (an empty
	// *_HEADER_NAME is the replacement) but logs a deprecation warning. A new
	// *_HEADER_NAME config always takes precedence over the matching flag.
	DisableDefaultEventIDHeader   bool `yaml:"disable_default_event_id_header" env:"DESTINATIONS_WEBHOOK_DISABLE_DEFAULT_EVENT_ID_HEADER" desc:"Deprecated: set DESTINATIONS_WEBHOOK_EVENT_ID_HEADER_NAME to an empty string to disable the event ID header instead. Only applies to 'default' mode." required:"N"`
	DisableDefaultSignatureHeader bool `yaml:"disable_default_signature_header" env:"DESTINATIONS_WEBHOOK_DISABLE_DEFAULT_SIGNATURE_HEADER" desc:"Deprecated: set DESTINATIONS_WEBHOOK_SIGNATURE_HEADER_NAME to an empty string to disable the signature header instead. Only applies to 'default' mode." required:"N"`
	DisableDefaultTimestampHeader bool `yaml:"disable_default_timestamp_header" env:"DESTINATIONS_WEBHOOK_DISABLE_DEFAULT_TIMESTAMP_HEADER" desc:"Deprecated: set DESTINATIONS_WEBHOOK_TIMESTAMP_HEADER_NAME to an empty string to disable the timestamp header instead. Only applies to 'default' mode." required:"N"`
	DisableDefaultTopicHeader     bool `yaml:"disable_default_topic_header" env:"DESTINATIONS_WEBHOOK_DISABLE_DEFAULT_TOPIC_HEADER" desc:"Deprecated: set DESTINATIONS_WEBHOOK_TOPIC_HEADER_NAME to an empty string to disable the topic header instead." required:"N"`

	TimestampFormat string `yaml:"timestamp_format" env:"DESTINATIONS_WEBHOOK_TIMESTAMP_FORMAT" desc:"Format of the timestamp header: 'rfc3339', 'unix' (seconds since the epoch) or 'iso8601_milli_no_offset' (UTC with milliseconds and no offset, e.g. '2026-10-05T15:02:25.447'). Defaults to 'rfc3339'. Only applies to 'default' mode." required:"N"`

	SignatureContentTemplate string `yaml:"signature_content_template" env:"DESTINATIONS_WEBHOOK_SIGNATURE_CONTENT_TEMPLATE" desc:"Go template for constructing the content to be signed for webhook requests. Only applies to 'default' mode." required:"N"`
	SignatureHeaderTemplate  string `yaml:"signature_header_template" env:"DESTINATIONS_WEBHOOK_SIGNATURE_HEADER_TEMPLATE" desc:"Go template for the value of the signature header. Only applies to 'default' mode." required:"N"`
	SignatureEncoding        string `yaml:"signature_encoding" env:"DESTINATIONS_WEBHOOK_SIGNATURE_ENCODING" desc:"Encoding for the signature (e.g., 'hex', 'base64'). Only applies to 'default' mode." required:"N"`
	SignatureAlgorithm       string `yaml:"signature_algorithm" env:"DESTINATIONS_WEBHOOK_SIGNATURE_ALGORITHM" desc:"Algorithm used for signing webhook requests (e.g., 'hmac-sha256'). Only applies to 'default' mode." required:"N"`
	SignatureSecretEncoding  string `yaml:"signature_secret_encoding" env:"DESTINATIONS_WEBHOOK_SIGNATURE_SECRET_ENCODING" desc:"How the HMAC key is derived from the destination secret: 'raw' uses the secret string as-is, 'base64' and 'hex' decode it. Defaults to 'raw'. DESTINATIONS_WEBHOOK_SIGNING_SECRET_TEMPLATE must generate secrets this encoding can decode. Only applies to 'default' mode." required:"N"`
	SignatureSecretPrefix    string `yaml:"signature_secret_prefix" env:"DESTINATIONS_WEBHOOK_SIGNATURE_SECRET_PREFIX" desc:"Prefix stripped from the destination secret before decoding (e.g., 'whsec_'). Ignored when DESTINATIONS_WEBHOOK_SIGNATURE_SECRET_ENCODING is 'raw'. Only applies to 'default' mode." required:"N"`
	SigningSecretTemplate    string `yaml:"signing_secret_template" env:"DESTINATIONS_WEBHOOK_SIGNING_SECRET_TEMPLATE" desc:"Go template for generating webhook signing secrets. Available variables: {{.RandomHex}} (64-char hex), {{.RandomBase64}} (base64-encoded), {{.RandomAlphanumeric}} (32-char alphanumeric). Defaults to 'whsec_{{.RandomHex}}'. Only applies to 'default' mode." required:"N"`
	MaxResponseBodyBytes     int    `yaml:"max_response_body_bytes" env:"DESTINATIONS_WEBHOOK_MAX_RESPONSE_BODY_BYTES" desc:"Maximum size in bytes of a destination's response body stored on the delivery attempt. Responses larger than this are replaced with a placeholder so the attempt log stays under the event queue's per-message size limit (oversized log messages fail to publish and retry indefinitely). Default: 131072 (128 KiB). Set to 0 to disable the cap." required:"N"`
	FollowRedirects          bool   `yaml:"follow_redirects" env:"DESTINATIONS_WEBHOOK_FOLLOW_REDIRECTS" desc:"If true, webhook deliveries follow redirects (up to 10). Defaults to false: a 3xx response fails the attempt." required:"N"`
	RespectRetryAfter        bool   `yaml:"respect_retry_after" env:"DESTINATIONS_WEBHOOK_RESPECT_RETRY_AFTER" desc:"If true, a 429 or 503 response with a valid Retry-After header (seconds or an HTTP date) delays the next automatic retry to at least that long, up to DESTINATIONS_WEBHOOK_RETRY_AFTER_MAX_SECONDS. It never makes a retry sooner than the retry schedule. The attempt still counts toward the retry limit and consecutive failures. Defaults to false." required:"N"`
	RetryAfterMaxSeconds     int    `yaml:"retry_after_max_seconds" env:"DESTINATIONS_WEBHOOK_RETRY_AFTER_MAX_SECONDS" desc:"Longest delay in seconds a Retry-After header can set when DESTINATIONS_WEBHOOK_RESPECT_RETRY_AFTER is true. 0 or unset uses the longest delay of the retry policy: the largest RETRY_SCHEDULE entry, or the last exponential backoff delay. At most 9999999, the retry scheduler's limit. Default: 0 (auto)." required:"N"`

	Compat DestinationWebhookCompatConfig `yaml:"compat" desc:"A second signature sent alongside the primary one, so receivers verifying an older scheme keep working while they migrate."`
}

// DestinationWebhookCompatConfig mirrors the primary signature options. It is
// enabled by setting SignatureHeaderName; the other signature options then
// fall back to the same defaults as the primary signature.
type DestinationWebhookCompatConfig struct {
	SignatureHeaderName      string          `yaml:"signature_header_name" env:"DESTINATIONS_WEBHOOK_COMPAT_SIGNATURE_HEADER_NAME" desc:"Complete name of the compat signature header. Setting it enables the compat signature." required:"N"`
	SignatureContentTemplate string          `yaml:"signature_content_template" env:"DESTINATIONS_WEBHOOK_COMPAT_SIGNATURE_CONTENT_TEMPLATE" desc:"Go template for the content signed by the compat signature. Same variables as DESTINATIONS_WEBHOOK_SIGNATURE_CONTENT_TEMPLATE. Defaults to '{{.Body}}'." required:"N"`
	SignatureHeaderTemplate  string          `yaml:"signature_header_template" env:"DESTINATIONS_WEBHOOK_COMPAT_SIGNATURE_HEADER_TEMPLATE" desc:"Go template for the value of the compat signature header. Same variables as DESTINATIONS_WEBHOOK_SIGNATURE_HEADER_TEMPLATE. Defaults to 'v0={{.Signatures | join \",\"}}'." required:"N"`
	SignatureEncoding        string          `yaml:"signature_encoding" env:"DESTINATIONS_WEBHOOK_COMPAT_SIGNATURE_ENCODING" desc:"Encoding for the compat signature ('hex' or 'base64'). Defaults to 'hex'." required:"N"`
	SignatureAlgorithm       string          `yaml:"signature_algorithm" env:"DESTINATIONS_WEBHOOK_COMPAT_SIGNATURE_ALGORITHM" desc:"Algorithm for the compat signature (e.g., 'hmac-sha256'). Defaults to 'hmac-sha256'." required:"N"`
	SignatureSecretEncoding  string          `yaml:"signature_secret_encoding" env:"DESTINATIONS_WEBHOOK_COMPAT_SIGNATURE_SECRET_ENCODING" desc:"How the compat signature derives its HMAC key from the destination secret: 'raw', 'base64' or 'hex'. Defaults to 'raw'. A destination whose secret can't be decoded doesn't receive the compat signature." required:"N"`
	SignatureSecretPrefix    string          `yaml:"signature_secret_prefix" env:"DESTINATIONS_WEBHOOK_COMPAT_SIGNATURE_SECRET_PREFIX" desc:"Prefix stripped from the destination secret before decoding for the compat signature (e.g., 'whsec_')." required:"N"`
	Headers                  HeaderTemplates `yaml:"headers" env:"DESTINATIONS_WEBHOOK_COMPAT_HEADERS" desc:"Additional headers sent with the compat signature, as comma-separated 'name=template' pairs. Available variables: {{.EventID}}, {{.Topic}}, {{.Timestamp}}. Use '\\,' for a literal comma in a template. Example: 'webhook-id={{.EventID}},webhook-timestamp={{.Timestamp.Unix}}'." required:"N"`
}

// toProviderConfig returns nil when the compat signature isn't configured.
func (c *DestinationWebhookCompatConfig) toProviderConfig() *destwebhook.CompatSignatureConfig {
	if strings.TrimSpace(c.SignatureHeaderName) == "" {
		return nil
	}

	cfg := &destwebhook.CompatSignatureConfig{
		SignatureHeaderName:      c.SignatureHeaderName,
		SignatureContentTemplate: c.SignatureContentTemplate,
		SignatureHeaderTemplate:  c.SignatureHeaderTemplate,
		SignatureEncoding:        c.SignatureEncoding,
		SignatureAlgorithm:       c.SignatureAlgorithm,
		SecretEncoding:           c.SignatureSecretEncoding,
		SecretPrefix:             c.SignatureSecretPrefix,
	}
	if cfg.SignatureContentTemplate == "" {
		cfg.SignatureContentTemplate = destwebhook.DefaultSignatureContentTmpl
	}
	if cfg.SignatureHeaderTemplate == "" {
		cfg.SignatureHeaderTemplate = destwebhook.DefaultSignatureHeaderTmpl
	}
	if cfg.SignatureEncoding == "" {
		cfg.SignatureEncoding = destwebhook.DefaultEncoding
	}
	if cfg.SignatureAlgorithm == "" {
		cfg.SignatureAlgorithm = destwebhook.DefaultAlgorithm
	}

	if len(c.Headers) > 0 {
		cfg.Headers = map[string]string(c.Headers)
	}

	return cfg
}

// toConfig converts WebhookConfig to the provider config - private since it's only used internally
// Config guarantees all required values are set via setDefaults()
func (c *DestinationWebhookConfig) toConfig() *destregistrydefault.DestWebhookConfig {
	// HeaderPrefix: config provides mode-specific defaults
	// - user sets "" → config applies default based on mode ("x-outpost-" or "webhook-")
	// - user sets " " → whitespace passes through → provider trims to "" (disabled)
	// - user sets explicit value → passes through as-is
	headerPrefix := c.HeaderPrefix
	if headerPrefix == "" {
		// Apply mode-specific default only when truly empty (not whitespace)
		if c.Mode == "standard" {
			headerPrefix = destwebhook.StandardHeaderPrefix
		} else {
			headerPrefix = destwebhook.DefaultHeaderPrefix
		}
	}

	cfg := &destregistrydefault.DestWebhookConfig{
		Compat:                   c.Compat.toProviderConfig(),
		SignatureSecretEncoding:  c.SignatureSecretEncoding,
		SignatureSecretPrefix:    c.SignatureSecretPrefix,
		ProxyURL:                 c.ProxyURL,
		HeaderPrefix:             headerPrefix,
		EventIDHeader:            resolveWebhookHeaderName(c.EventIDHeaderName, c.DisableDefaultEventIDHeader),
		SignatureHeader:          resolveWebhookHeaderName(c.SignatureHeaderName, c.DisableDefaultSignatureHeader),
		TimestampHeader:          resolveWebhookHeaderName(c.TimestampHeaderName, c.DisableDefaultTimestampHeader),
		TopicHeader:              resolveWebhookHeaderName(c.TopicHeaderName, c.DisableDefaultTopicHeader),
		TimestampFormat:          c.TimestampFormat,
		SignatureContentTemplate: c.SignatureContentTemplate,
		SignatureHeaderTemplate:  c.SignatureHeaderTemplate,
		SignatureEncoding:        c.SignatureEncoding,
		SignatureAlgorithm:       c.SignatureAlgorithm,
		SigningSecretTemplate:    c.SigningSecretTemplate,
		MaxResponseBodyBytes:     c.MaxResponseBodyBytes,
		FollowRedirects:          c.FollowRedirects,
		RespectRetryAfter:        c.RespectRetryAfter,
		RetryAfterMax:            time.Duration(c.RetryAfterMaxSeconds) * time.Second,
	}
	if c.Mode == "standard" {
		applyStandardWebhooks(cfg)
	}
	return cfg
}

// applyStandardWebhooks is standard mode. The provider has no notion of
// modes: config sets the options that define the Standard Webhooks format
// here, and the configured values for them are ignored (see
// standardModeWarnings). The prefix, topic header, compat signature, proxy
// and response cap still apply.
func applyStandardWebhooks(cfg *destregistrydefault.DestWebhookConfig) {
	cfg.MetadataName = destwebhook.StandardMetadataName
	cfg.SignatureContentTemplate = destwebhook.StandardSignatureContentTmpl
	cfg.SignatureHeaderTemplate = destwebhook.StandardSignatureHeaderTmpl
	cfg.SignatureEncoding = destwebhook.StandardEncoding
	cfg.SignatureAlgorithm = destwebhook.DefaultAlgorithm
	cfg.SigningSecretTemplate = destwebhook.StandardSigningSecretTmpl
	cfg.SignatureSecretEncoding = destwebhook.StandardSecretEncoding
	cfg.SignatureSecretPrefix = destwebhook.StandardSecretPrefix
	cfg.TimestampFormat = destwebhook.StandardTimestampFormat
	cfg.EventIDHeader = destregistrydefault.WebhookHeaderConfig{Name: strings.TrimSpace(cfg.HeaderPrefix) + destwebhook.StandardEventIDHeaderKey}
	cfg.SignatureHeader = destregistrydefault.WebhookHeaderConfig{}
	cfg.TimestampHeader = destregistrydefault.WebhookHeaderConfig{}
}

// standardModeWarnings names each option set to a non-default value that
// standard mode ignores.
func (c *DestinationWebhookConfig) standardModeWarnings() []string {
	if c.Mode != "standard" {
		return nil
	}
	isSet := func(o OptionalString) bool { _, set := o.Get(); return set }
	var ignored []string
	for _, o := range []struct {
		env   string
		isSet bool
	}{
		{"DESTINATIONS_WEBHOOK_EVENT_ID_HEADER_NAME", isSet(c.EventIDHeaderName)},
		{"DESTINATIONS_WEBHOOK_SIGNATURE_HEADER_NAME", isSet(c.SignatureHeaderName)},
		{"DESTINATIONS_WEBHOOK_TIMESTAMP_HEADER_NAME", isSet(c.TimestampHeaderName)},
		{"DESTINATIONS_WEBHOOK_DISABLE_DEFAULT_EVENT_ID_HEADER", c.DisableDefaultEventIDHeader},
		{"DESTINATIONS_WEBHOOK_DISABLE_DEFAULT_SIGNATURE_HEADER", c.DisableDefaultSignatureHeader},
		{"DESTINATIONS_WEBHOOK_DISABLE_DEFAULT_TIMESTAMP_HEADER", c.DisableDefaultTimestampHeader},
		{"DESTINATIONS_WEBHOOK_TIMESTAMP_FORMAT", c.TimestampFormat != ""},
		{"DESTINATIONS_WEBHOOK_SIGNATURE_CONTENT_TEMPLATE", c.SignatureContentTemplate != destwebhook.DefaultSignatureContentTmpl},
		{"DESTINATIONS_WEBHOOK_SIGNATURE_HEADER_TEMPLATE", c.SignatureHeaderTemplate != destwebhook.DefaultSignatureHeaderTmpl},
		{"DESTINATIONS_WEBHOOK_SIGNATURE_ENCODING", c.SignatureEncoding != destwebhook.DefaultEncoding},
		{"DESTINATIONS_WEBHOOK_SIGNATURE_ALGORITHM", c.SignatureAlgorithm != destwebhook.DefaultAlgorithm},
		{"DESTINATIONS_WEBHOOK_SIGNATURE_SECRET_ENCODING", c.SignatureSecretEncoding != ""},
		{"DESTINATIONS_WEBHOOK_SIGNATURE_SECRET_PREFIX", c.SignatureSecretPrefix != ""},
		{"DESTINATIONS_WEBHOOK_SIGNING_SECRET_TEMPLATE", c.SigningSecretTemplate != destwebhook.DefaultSigningSecretTmpl},
	} {
		if o.isSet {
			ignored = append(ignored, fmt.Sprintf("%s is ignored in standard webhook mode.", o.env))
		}
	}
	return ignored
}

// resolveWebhookHeaderName applies the three-state rule for a webhook header
// name, folding in the deprecated DISABLE_* flag for backward compatibility:
//   - name set to a value  -> {Name: value}                 (pin exact name)
//   - name set to "" or whitespace-only -> {Disabled: true} (disable)
//   - name unset, flag true -> {Disabled: true}             (deprecated disable)
//   - name unset, flag false -> {}                          (provider builds <prefix>+key)
//
// A set name always wins over the deprecated flag.
func resolveWebhookHeaderName(name OptionalString, deprecatedDisable bool) destregistrydefault.WebhookHeaderConfig {
	if value, set := name.Get(); set {
		if strings.TrimSpace(value) == "" {
			return destregistrydefault.WebhookHeaderConfig{Disabled: true}
		}
		return destregistrydefault.WebhookHeaderConfig{Name: value}
	}
	if deprecatedDisable {
		return destregistrydefault.WebhookHeaderConfig{Disabled: true}
	}
	return destregistrydefault.WebhookHeaderConfig{}
}

// deprecationWarnings returns a message for each deprecated DISABLE_* flag that
// is actively set to true (the case that changes behavior). A set *_HEADER_NAME
// config still takes precedence over the flag, but the warning is emitted
// regardless so operators migrate off the deprecated var.
func (c *DestinationWebhookConfig) deprecationWarnings() []string {
	var warnings []string
	for _, d := range []struct {
		enabled bool
		oldEnv  string
		newEnv  string
	}{
		{c.DisableDefaultEventIDHeader, "DESTINATIONS_WEBHOOK_DISABLE_DEFAULT_EVENT_ID_HEADER", "DESTINATIONS_WEBHOOK_EVENT_ID_HEADER_NAME"},
		{c.DisableDefaultSignatureHeader, "DESTINATIONS_WEBHOOK_DISABLE_DEFAULT_SIGNATURE_HEADER", "DESTINATIONS_WEBHOOK_SIGNATURE_HEADER_NAME"},
		{c.DisableDefaultTimestampHeader, "DESTINATIONS_WEBHOOK_DISABLE_DEFAULT_TIMESTAMP_HEADER", "DESTINATIONS_WEBHOOK_TIMESTAMP_HEADER_NAME"},
		{c.DisableDefaultTopicHeader, "DESTINATIONS_WEBHOOK_DISABLE_DEFAULT_TOPIC_HEADER", "DESTINATIONS_WEBHOOK_TOPIC_HEADER_NAME"},
	} {
		if d.enabled {
			warnings = append(warnings, fmt.Sprintf(
				"%s is deprecated and will be removed in a future version. Set %s to an empty string to disable the header instead.",
				d.oldEnv, d.newEnv,
			))
		}
	}
	if strings.TrimSpace(c.ProxyURL) != "" {
		warnings = append(warnings, "DESTINATIONS_WEBHOOK_PROXY_URL is deprecated and will be removed in a future version. Use DESTINATIONS_PROXY_URL instead.")
	}
	return warnings
}

// AWS Kinesis configuration
type DestinationAWSKinesisConfig struct {
	MetadataInPayload bool `yaml:"metadata_in_payload" env:"DESTINATIONS_AWS_KINESIS_METADATA_IN_PAYLOAD" desc:"If true, includes Outpost metadata (event ID, topic, etc.) within the Kinesis record payload." required:"N"`
}

// toConfig converts AWSKinesisConfig to the provider config
func (c *DestinationAWSKinesisConfig) toConfig() *destregistrydefault.DestAWSKinesisConfig {
	return &destregistrydefault.DestAWSKinesisConfig{
		MetadataInPayload: c.MetadataInPayload,
	}
}

// AWS EventBridge configuration
type DestinationAWSEventBridgeConfig struct {
	Source string `yaml:"source" env:"DESTINATIONS_AWS_EVENTBRIDGE_SOURCE" desc:"The EventBridge 'Source' set on every event published by AWS EventBridge destinations. Must not be empty or start with 'aws.'. Defaults to 'outpost'." required:"N"`
}

// toConfig converts DestinationAWSEventBridgeConfig to the provider config
func (c *DestinationAWSEventBridgeConfig) toConfig() *destregistrydefault.DestAWSEventBridgeConfig {
	return &destregistrydefault.DestAWSEventBridgeConfig{
		Source: c.Source,
	}
}
