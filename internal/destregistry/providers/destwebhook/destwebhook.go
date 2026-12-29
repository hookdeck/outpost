package destwebhook

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/hookdeck/outpost/internal/destregistry"
	"github.com/hookdeck/outpost/internal/destregistry/metadata"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/hookdeck/outpost/internal/netguard"
)

const checkURLTimeout = 5 * time.Second

const (
	DefaultEncoding             = "hex"
	DefaultAlgorithm            = "hmac-sha256"
	DefaultHeaderPrefix         = "x-outpost-"
	DefaultSignatureContentTmpl = "{{.Body}}"
	DefaultSignatureHeaderTmpl  = "v0={{.Signatures | join \",\"}}"
	DefaultSigningSecretTmpl    = "whsec_{{.RandomHex}}"
)

// Timestamp header formats.
const (
	TimestampFormatRFC3339              = "rfc3339"
	TimestampFormatUnix                 = "unix" // seconds since the epoch, as Standard Webhooks requires
	TimestampFormatISO8601MilliNoOffset = "iso8601_milli_no_offset"
)

// TimestampLayoutISO8601MilliNoOffset renders
// TimestampFormatISO8601MilliNoOffset: UTC with milliseconds and no offset
// (e.g. 2026-10-05T15:02:25.447), the shape Python's
// datetime.isoformat(timespec="milliseconds") produces for a naive datetime.
const TimestampLayoutISO8601MilliNoOffset = "2006-01-02T15:04:05.000"

// Reserved headers that cannot be set via config.custom_headers or
// credentials.custom_headers
var reservedHeaders = map[string]bool{
	"content-type":   true,
	"content-length": true,
	"host":           true,
	"connection":     true,
	"user-agent":     true,
}

// Valid header name pattern (RFC 7230 token)
var headerNameRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)

// ValidateCustomHeaders validates custom header names and values
func ValidateCustomHeaders(headers map[string]string) error {
	return validateHeaders("config.custom_headers", headers)
}

// validateHeaders validates header names and values, reporting errors under
// field (e.g. "config.custom_headers").
func validateHeaders(field string, headers map[string]string) error {
	if len(headers) == 0 {
		return nil
	}

	var errors []destregistry.ValidationErrorDetail

	for name, value := range headers {
		// Check header name format
		if !headerNameRegex.MatchString(name) {
			errors = append(errors, destregistry.ValidationErrorDetail{
				Field: fmt.Sprintf("%s.%s", field, name),
				Type:  "pattern",
			})
			continue
		}

		// Check reserved headers (case-insensitive)
		if reservedHeaders[strings.ToLower(name)] {
			errors = append(errors, destregistry.ValidationErrorDetail{
				Field: fmt.Sprintf("%s.%s", field, name),
				Type:  "forbidden",
			})
			continue
		}

		// Check value is not empty
		if value == "" {
			errors = append(errors, destregistry.ValidationErrorDetail{
				Field: fmt.Sprintf("%s.%s", field, name),
				Type:  "required",
			})
		}
	}

	if len(errors) > 0 {
		return destregistry.NewErrDestinationValidation(errors)
	}
	return nil
}

// headerConfig is the resolved directive for a single system header: an empty
// name with disabled=false means "use the default '<prefix>' + key".
type headerConfig struct {
	name     string
	disabled bool
}

type WebhookDestination struct {
	*destregistry.BaseProvider
	metadataName             string
	headerPrefix             string
	userAgent                string
	proxy                    []*url.URL
	guard                    *netguard.Guard
	signatureContentTemplate string
	signatureHeaderTemplate  string
	eventIDHeader            headerConfig
	signatureHeader          headerConfig
	timestampHeader          headerConfig
	topicHeader              headerConfig
	timestampFormat          string
	encoding                 string
	algorithm                string
	secretEncoding           string
	secretPrefix             string
	compatConfig             *CompatSignatureConfig
	// Built once in New() and shared by every publisher; parsed templates are
	// safe for parallel execution. Building them per destination gave each
	// cached publisher its own copy of two sprig function maps (~44 KB retained
	// per publisher).
	scheme  *signatureScheme
	primary headerSet
	compat  *compatSignature

	rawSigningSecretTemplate string
	signingSecretTemplate    *template.Template
	maxResponseBodyBytes     int
	followRedirects          bool
	respectRetryAfter        bool
	retryAfterMax            time.Duration

	// httpClient is shared by every publisher this provider creates. Nothing
	// in its configuration varies per destination — user agent, proxy and the
	// transport wrapper are all provider-level — so a client per destination
	// would just give each one its own two-connection idle pool. See
	// destregistry.PoolSizing.
	//
	// Only connection-level concerns justify a separate client. Headers, auth,
	// timeouts and body limits are per-request and belong on the request. If
	// per-destination proxy settings or client certificates are ever needed,
	// transports should be keyed by that configuration and shared within a key
	// — not built per destination.
	httpClient   *http.Client
	pool         destregistry.PoolSizing
	onConnection func(reused bool)
}

type WebhookDestinationConfig struct {
	URL           string
	CustomHeaders map[string]string
	// CredentialHeaders come from credentials.custom_headers: sent like
	// CustomHeaders, but encrypted at rest and masked in API responses.
	CredentialHeaders map[string]string
}

// customHeadersKey is the key of the header maps in config and credentials,
// each a JSON object of header name to value.
const customHeadersKey = "custom_headers"

type WebhookSecret struct {
	Key       string     `json:"key"`
	CreatedAt time.Time  `json:"created_at"`
	InvalidAt *time.Time `json:"invalid_at,omitempty"`
}

type WebhookDestinationCredentials struct {
	Secret                  string    `json:"secret"`
	PreviousSecret          string    `json:"previous_secret,omitempty"`
	PreviousSecretInvalidAt time.Time `json:"previous_secret_invalid_at,omitempty"`
}

var _ destregistry.Provider = (*WebhookDestination)(nil)

// Option is a functional option for configuring WebhookDestination
type Option func(*WebhookDestination)

// WithHeaderPrefix sets the prefix for webhook request headers.
// The prefix is trimmed of whitespace. An empty string disables the prefix entirely.
// Config is responsible for providing the appropriate default ("x-outpost-" or "webhook-").
func WithHeaderPrefix(prefix string) Option {
	return func(w *WebhookDestination) {
		w.headerPrefix = strings.TrimSpace(prefix)
	}
}

// WithUserAgent sets the user agent for the webhook request
func WithUserAgent(userAgent string) Option {
	return func(w *WebhookDestination) {
		w.userAgent = userAgent
	}
}

// WithMetadataName selects the metadata/providers entry (schema and
// instructions) the provider is described by. Defaults to "webhook".
func WithMetadataName(name string) Option {
	return func(w *WebhookDestination) {
		w.metadataName = name
	}
}

// WithProxy routes every request through the given forward proxies,
// nearest hop first. See proxychain.Parse.
func WithProxy(hops []*url.URL) Option {
	return func(w *WebhookDestination) {
		w.proxy = hops
	}
}

// WithAddressGuard limits webhooks to addresses the guard allows: on
// create/update, and on every delivery made without a forward proxy.
func WithAddressGuard(g *netguard.Guard) Option {
	return func(w *WebhookDestination) {
		w.guard = g
	}
}

// WithMaxResponseBodyBytes caps how much of the destination response body is
// stored on the attempt. 0 (default) disables the cap.
func WithMaxResponseBodyBytes(maxBytes int) Option {
	return func(w *WebhookDestination) {
		w.maxResponseBodyBytes = maxBytes
	}
}

// WithFollowRedirects makes deliveries follow redirects (up to 10) and judge
// the attempt on the final response. Off by default: a 3xx fails the attempt.
func WithFollowRedirects(follow bool) Option {
	return func(w *WebhookDestination) {
		w.followRedirects = follow
	}
}

// WithRetryAfter makes a 429 or 503 response's Retry-After header delay the
// next automatic retry, up to maxDelay. Off by default: the retry schedule
// alone times retries.
func WithRetryAfter(respect bool, maxDelay time.Duration) Option {
	return func(w *WebhookDestination) {
		w.respectRetryAfter = respect
		w.retryAfterMax = maxDelay
	}
}

// WithConnectionPool sizes the shared client's idle connection pool. The zero
// value leaves Go's defaults in place.
func WithConnectionPool(pool destregistry.PoolSizing) Option {
	return func(w *WebhookDestination) {
		w.pool = pool
	}
}

// WithConnectionObserver registers a callback invoked once per request with
// whether the underlying connection was reused.
func WithConnectionObserver(fn func(reused bool)) Option {
	return func(w *WebhookDestination) {
		w.onConnection = fn
	}
}

// WithEventIDHeader sets the event ID header directive. A non-empty name pins
// the exact header name (bypassing "<prefix>event-id"); disabled omits the
// header. The name is trimmed of whitespace.
func WithEventIDHeader(name string, disabled bool) Option {
	return func(w *WebhookDestination) {
		w.eventIDHeader = headerConfig{name: strings.TrimSpace(name), disabled: disabled}
	}
}

// WithSignatureHeader sets the signature header directive. A non-empty name pins
// the exact header name (bypassing "<prefix>signature"); disabled omits the
// header. The name is trimmed of whitespace.
func WithSignatureHeader(name string, disabled bool) Option {
	return func(w *WebhookDestination) {
		w.signatureHeader = headerConfig{name: strings.TrimSpace(name), disabled: disabled}
	}
}

// WithTimestampHeader sets the timestamp header directive. A non-empty name pins
// the exact header name (bypassing "<prefix>timestamp"); disabled omits the
// header. The name is trimmed of whitespace.
func WithTimestampHeader(name string, disabled bool) Option {
	return func(w *WebhookDestination) {
		w.timestampHeader = headerConfig{name: strings.TrimSpace(name), disabled: disabled}
	}
}

// WithTopicHeader sets the topic header directive. A non-empty name pins the
// exact header name (bypassing "<prefix>topic"); disabled omits the header. The
// name is trimmed of whitespace.
func WithTopicHeader(name string, disabled bool) Option {
	return func(w *WebhookDestination) {
		w.topicHeader = headerConfig{name: strings.TrimSpace(name), disabled: disabled}
	}
}

// WithTimestampFormat sets how the timestamp header renders the delivery time:
// TimestampFormatRFC3339 (the default), TimestampFormatUnix or
// TimestampFormatISO8601MilliNoOffset.
func WithTimestampFormat(format string) Option {
	return func(w *WebhookDestination) {
		w.timestampFormat = format
	}
}

func WithSignatureContentTemplate(template string) Option {
	return func(w *WebhookDestination) {
		w.signatureContentTemplate = template
	}
}

func WithSignatureHeaderTemplate(template string) Option {
	return func(w *WebhookDestination) {
		w.signatureHeaderTemplate = template
	}
}

func WithSignatureEncoding(encoding string) Option {
	return func(w *WebhookDestination) {
		w.encoding = encoding
	}
}

func WithSignatureAlgorithm(algorithm string) Option {
	return func(w *WebhookDestination) {
		w.algorithm = algorithm
	}
}

func WithSigningSecretTemplate(templateStr string) Option {
	return func(w *WebhookDestination) {
		w.rawSigningSecretTemplate = templateStr
	}
}

// signingSecretTemplateData holds the variables available in signing secret templates.
type signingSecretTemplateData struct {
	RandomHex          string
	RandomBase64       string
	RandomAlphanumeric string
}

func New(loader metadata.MetadataLoader, basePublisherOpts []destregistry.BasePublisherOption, opts ...Option) (*WebhookDestination, error) {
	destination := &WebhookDestination{metadataName: "webhook"}
	for _, opt := range opts {
		opt(destination)
	}
	base, err := destregistry.NewBaseProvider(loader, destination.metadataName, basePublisherOpts...)
	if err != nil {
		return nil, err
	}
	base.AllowCredentialKeys("secret", "previous_secret", "previous_secret_invalid_at")
	destination.BaseProvider = base

	// Validate all required configuration is provided
	// Config is responsible for setting defaults - provider requires explicit values
	// Note: headerPrefix may be empty (after trimming) to disable prefix entirely
	if destination.rawSigningSecretTemplate == "" {
		return nil, fmt.Errorf("signing secret template is required")
	}
	switch destination.timestampFormat {
	case "", TimestampFormatRFC3339, TimestampFormatUnix, TimestampFormatISO8601MilliNoOffset:
	default:
		return nil, fmt.Errorf("invalid timestamp format %q: must be one of %s, %s, %s", destination.timestampFormat, TimestampFormatRFC3339, TimestampFormatUnix, TimestampFormatISO8601MilliNoOffset)
	}
	destination.scheme, err = newSignatureScheme(signatureSchemeConfig{
		ContentTemplate: destination.signatureContentTemplate,
		HeaderTemplate:  destination.signatureHeaderTemplate,
		Encoding:        destination.encoding,
		Algorithm:       destination.algorithm,
		SecretEncoding:  destination.secretEncoding,
		SecretPrefix:    destination.secretPrefix,
	})
	if err != nil {
		return nil, err
	}
	if !destination.signatureHeader.disabled {
		destination.primary.signatureName = resolveHeaderName(destination.signatureHeader, destination.headerPrefix, "signature")
	}

	// Validate the four system headers: reject invalid/reserved pinned names, and
	// reject collisions between the effective names (pinned name, or "<prefix>" +
	// key) of two enabled headers. A collision would make emission order-dependent
	// since Format writes headers from a map, so whichever iterated last would
	// silently win.
	seenNames := map[string]string{}
	for _, h := range []struct {
		label string
		key   string
		cfg   headerConfig
	}{
		{"event ID", "event-id", destination.eventIDHeader},
		{"signature", "signature", destination.signatureHeader},
		{"timestamp", "timestamp", destination.timestampHeader},
		{"topic", "topic", destination.topicHeader},
	} {
		if h.cfg.disabled {
			continue
		}
		if h.cfg.name != "" {
			if !headerNameRegex.MatchString(h.cfg.name) {
				return nil, fmt.Errorf("invalid %s header name %q: must match %s", h.label, h.cfg.name, headerNameRegex.String())
			}
			if reservedHeaders[strings.ToLower(h.cfg.name)] {
				return nil, fmt.Errorf("invalid %s header name %q: reserved header", h.label, h.cfg.name)
			}
		}
		// HTTP header names are case-insensitive, so compare lowercased.
		effective := strings.ToLower(resolveHeaderName(h.cfg, destination.headerPrefix, h.key))
		if other, ok := seenNames[effective]; ok {
			return nil, fmt.Errorf("%s and %s headers resolve to the same name %q; pin distinct names or disable one", other, h.label, effective)
		}
		seenNames[effective] = h.label
	}

	if destination.compatConfig != nil {
		destination.compat, err = newCompatSignature(destination.compatConfig)
		if err != nil {
			return nil, err
		}
		// Compat headers go on the request before the primary ones, so a compat
		// name that matches a primary header would be overwritten silently.
		for _, name := range destination.compat.names() {
			if other, ok := seenNames[strings.ToLower(name)]; ok {
				return nil, fmt.Errorf("compat header %q collides with the primary %s header", name, other)
			}
		}
	}

	// Parse signing secret template — fail on invalid syntax
	tmpl, err := template.New("signing_secret").Funcs(templateFuncs).Parse(destination.rawSigningSecretTemplate)
	if err != nil {
		return nil, fmt.Errorf("invalid signing secret template %q: %w", destination.rawSigningSecretTemplate, err)
	}
	destination.signingSecretTemplate = tmpl

	// A generated secret must be usable as the primary signing key, otherwise
	// every destination created without an explicit secret fails at delivery.
	sample, err := destination.renderSigningSecret(sampleSigningSecretData)
	if err != nil {
		return nil, err
	}
	if _, err := decodeSecretKey(sample, destination.secretEncoding, destination.secretPrefix); err != nil {
		return nil, fmt.Errorf("signing secret template output %q can't be decoded with signature secret encoding %q: %w",
			sample, destination.secretEncoding, err)
	}

	httpClient, err := destregistry.NewHTTPClient(destregistry.HTTPClientConfig{
		UserAgent:     &destination.userAgent,
		Proxy:         destination.proxy,
		Guard:         destination.guard,
		WrapTransport: WrapTransport,
		Pool:          destination.pool,
		OnConnection:  destination.onConnection,
	})
	if err != nil {
		return nil, err
	}
	// When following redirects, at most 10 hops as in Go's default policy,
	// and credentials.custom_headers are dropped once a hop leaves the original
	// host.
	// Without a proxy the guard checks every hop at dial time; with one, the
	// proxy must refuse private targets.
	if !destination.followRedirects {
		httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	} else {
		httpClient.CheckRedirect = checkRedirectDropCredentialHeaders
	}
	destination.httpClient = httpClient

	return destination, nil
}

func (d *WebhookDestination) ComputeTarget(destination *models.Destination) destregistry.DestinationTarget {
	return destregistry.DestinationTarget{
		Target:    destination.Config["url"],
		TargetURL: "",
	}
}

// ObfuscateDestination overrides the base implementation to handle webhook secrets
func (d *WebhookDestination) ObfuscateDestination(destination *models.Destination) *models.Destination {
	result := *destination // shallow copy
	result.Config = make(map[string]string, len(destination.Config))
	result.Credentials = make(map[string]string, len(destination.Credentials))

	// Copy config values using base provider's logic
	for key, value := range destination.Config {
		result.Config[key] = value
	}

	// Check if previous_secret has expired
	skipPreviousSecret := false
	if invalidAtStr := destination.Credentials["previous_secret_invalid_at"]; invalidAtStr != "" {
		if invalidAt, err := time.Parse(time.RFC3339, invalidAtStr); err == nil {
			if time.Now().After(invalidAt) {
				skipPreviousSecret = true
			}
		}
	}

	// Copy credentials, omitting expired previous_secret fields
	// NOTE: The signing secrets are intentionally not obfuscated for now because:
	// 1. They're needed for secret rotation logic
	// 2. They're less security-critical than other provider credentials (e.g. AWS keys)
	// TODO: Implement proper secret obfuscation later if needed
	for key, value := range destination.Credentials {
		if skipPreviousSecret && (key == "previous_secret" || key == "previous_secret_invalid_at") {
			continue
		}
		if key == customHeadersKey {
			result.Credentials[key] = obfuscateHeaders(value)
			continue
		}
		result.Credentials[key] = value
	}

	return &result
}

// obfuscateHeaders masks every value of a JSON header map, keeping the names.
// A value that doesn't parse is masked whole.
func obfuscateHeaders(raw string) string {
	var headers map[string]string
	if err := json.Unmarshal([]byte(raw), &headers); err != nil {
		return destregistry.ObfuscateValue(raw)
	}
	for name, value := range headers {
		headers[name] = destregistry.ObfuscateValue(value)
	}
	masked, err := json.Marshal(headers)
	if err != nil {
		return destregistry.ObfuscateValue(raw)
	}
	return string(masked)
}

func (d *WebhookDestination) Validate(ctx context.Context, destination *models.Destination) error {
	config, creds, err := d.resolveConfig(ctx, destination)
	if err != nil {
		return err
	}
	for field, secret := range map[string]string{
		"credentials.secret":          creds.Secret,
		"credentials.previous_secret": creds.PreviousSecret,
	} {
		if secret == "" {
			continue
		}
		if _, err := d.scheme.decodeSecret(secret); err != nil {
			return destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{{
				Field: field,
				Type:  "invalid",
			}})
		}
	}
	return d.checkURL(ctx, config.URL)
}

// checkURL refuses a URL whose host resolves to an address the guard blocks.
// Every failure, resolver errors included, gives the same error, so the check
// can't be used to probe internal DNS.
func (d *WebhookDestination) checkURL(ctx context.Context, rawURL string) error {
	if d.guard == nil {
		return nil
	}
	fail := func(errType string) error {
		return destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{{
			Field: "config.url",
			Type:  errType,
		}})
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fail("invalid")
	}
	ctx, cancel := context.WithTimeout(ctx, checkURLTimeout)
	defer cancel()
	if err := d.guard.CheckURL(ctx, u); err != nil {
		return fail("address_not_allowed")
	}
	return nil
}

func (d *WebhookDestination) GetSignatureEncoding() string {
	return d.encoding
}

func (d *WebhookDestination) GetSignatureAlgorithm() string {
	return d.algorithm
}

func (d *WebhookDestination) CreatePublisher(ctx context.Context, destination *models.Destination) (destregistry.Publisher, error) {
	config, creds, err := d.resolveConfig(ctx, destination)
	if err != nil {
		return nil, err
	}

	// Convert credentials to WebhookSecret format
	now := time.Now()
	secrets := []WebhookSecret{
		{
			Key:       creds.Secret,
			CreatedAt: now,
		},
	}

	if creds.PreviousSecret != "" {
		secrets = append(secrets, WebhookSecret{
			Key:       creds.PreviousSecret,
			CreatedAt: now.Add(-1 * time.Hour), // Set to 1 hour before current secret
			InvalidAt: &creds.PreviousSecretInvalidAt,
		})
	}

	sm, err := d.scheme.manager(secrets)
	if err != nil {
		return nil, destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{{
			Field: "credentials.secret",
			Type:  "invalid",
		}})
	}

	// A secret the compat scheme can't decode is left out of the compat
	// signature: the primary one still verifies, so delivery shouldn't fail
	// over it. With no decodable secret the compat set is skipped entirely.
	var compatSM *SignatureManager
	if d.compat != nil {
		compatSM = d.compat.scheme.managerForDecodable(secrets)
	}

	return &WebhookPublisher{
		BasePublisher:        d.BaseProvider.NewPublisher(destregistry.WithDeliveryMetadata(destination.DeliveryMetadata)),
		httpClient:           d.httpClient,
		url:                  config.URL,
		headerPrefix:         d.headerPrefix,
		eventIDHeader:        d.eventIDHeader,
		signatureHeader:      d.signatureHeader,
		timestampHeader:      d.timestampHeader,
		topicHeader:          d.topicHeader,
		timestampFormat:      d.timestampFormat,
		secrets:              secrets,
		sm:                   sm,
		primary:              d.primary,
		compat:               d.compat,
		compatSM:             compatSM,
		bodyString:           d.scheme.rendersBody || d.primary.readsBody() || (compatSM != nil && (d.compat.scheme.rendersBody || d.compat.readsBody())),
		customHeaders:        config.CustomHeaders,
		credentialHeaders:    config.CredentialHeaders,
		maxResponseBodyBytes: d.maxResponseBodyBytes,
		respectRetryAfter:    d.respectRetryAfter,
		retryAfterMax:        d.retryAfterMax,
	}, nil
}

func (d *WebhookDestination) resolveConfig(ctx context.Context, destination *models.Destination) (*WebhookDestinationConfig, *WebhookDestinationCredentials, error) {
	if err := d.BaseProvider.Validate(ctx, destination); err != nil {
		return nil, nil, err
	}

	config := &WebhookDestinationConfig{
		URL: destination.Config["url"],
	}

	// Parse custom headers from config
	if headersJSON, ok := destination.Config["custom_headers"]; ok && headersJSON != "" {
		if err := json.Unmarshal([]byte(headersJSON), &config.CustomHeaders); err != nil {
			return nil, nil, destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{{
				Field: "config.custom_headers",
				Type:  "invalid",
			}})
		}
		if len(config.CustomHeaders) == 0 {
			config.CustomHeaders = nil
		} else if err := ValidateCustomHeaders(config.CustomHeaders); err != nil {
			return nil, nil, err
		}
	}

	credentialHeaders, err := parseCredentialHeaders(destination.Credentials[customHeadersKey])
	if err != nil {
		return nil, nil, err
	}
	for name := range credentialHeaders {
		for customName := range config.CustomHeaders {
			if strings.EqualFold(name, customName) {
				return nil, nil, destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{{
					Field: fmt.Sprintf("credentials.%s.%s", customHeadersKey, name),
					Type:  "invalid",
				}})
			}
		}
	}
	config.CredentialHeaders = credentialHeaders

	// Parse credentials directly from map
	creds := &WebhookDestinationCredentials{
		Secret:         destination.Credentials["secret"],
		PreviousSecret: destination.Credentials["previous_secret"],
	}

	// Skip validation if no relevant credentials are passed
	if destination.Credentials["secret"] == "" &&
		destination.Credentials["previous_secret"] == "" &&
		destination.Credentials["previous_secret_invalid_at"] == "" {
		return config, creds, nil
	}

	// If any credentials are passed, secret is required
	if creds.Secret == "" {
		return nil, nil, destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{{
			Field: "credentials.secret",
			Type:  "required",
		}})
	}

	// Parse previous_secret_invalid_at if present
	if invalidAtStr := destination.Credentials["previous_secret_invalid_at"]; invalidAtStr != "" {
		invalidAt, err := time.Parse(time.RFC3339, invalidAtStr)
		if err != nil {
			return nil, nil, destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{{
				Field: "credentials.previous_secret_invalid_at",
				Type:  "pattern",
			}})
		}
		creds.PreviousSecretInvalidAt = invalidAt
	}

	// If previous secret is provided, validate invalidation time
	if creds.PreviousSecret != "" && creds.PreviousSecretInvalidAt.IsZero() {
		return nil, nil, destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{{
			Field: "credentials.previous_secret_invalid_at",
			Type:  "required",
		}})
	}

	// If previous_secret_invalid_at is provided, validate previous_secret
	if !creds.PreviousSecretInvalidAt.IsZero() && creds.PreviousSecret == "" {
		return nil, nil, destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{{
			Field: "credentials.previous_secret",
			Type:  "required",
		}})
	}

	return config, creds, nil
}

// parseCredentialHeaders parses and validates credentials.custom_headers. An
// empty string or an empty object means no headers.
func parseCredentialHeaders(raw string) (map[string]string, error) {
	if raw == "" {
		return nil, nil
	}
	var headers map[string]string
	if err := json.Unmarshal([]byte(raw), &headers); err != nil {
		return nil, destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{{
			Field: "credentials." + customHeadersKey,
			Type:  "invalid",
		}})
	}
	if len(headers) == 0 {
		return nil, nil
	}
	if err := validateHeaders("credentials."+customHeadersKey, headers); err != nil {
		return nil, err
	}
	return headers, nil
}

// maxRedirects matches the net/http default redirect limit.
const maxRedirects = 10

type credentialHeaderNamesKey struct{}

// checkRedirectDropCredentialHeaders follows redirects like the net/http
// default policy, and drops the destination's credentials.custom_headers when
// a redirect leaves the host (host and port) of the original request.
func checkRedirectDropCredentialHeaders(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	if req.URL.Host == via[0].URL.Host {
		return nil
	}
	names, _ := req.Context().Value(credentialHeaderNamesKey{}).([]string)
	for _, name := range names {
		req.Header.Del(name)
	}
	return nil
}

// mergeHeaders applies a header map sent in a create or update to the saved
// one, header by header, like the API's merge-patch on config and credentials:
//   - a header not sent keeps its saved value;
//   - a header sent with a value gets that value;
//   - a header sent as null is removed.
//
// Names match case-insensitively. Removals apply before values, so a rename
// that only changes case ({"Authorization": null, "authorization": "..."})
// keeps the header; two values for the same name are rejected. A map equal to
// the saved one (on update, a field the request left out) is returned as is.
// Input that doesn't parse is returned as is for validation to reject. An
// empty result is returned as "", which removes the field.
func mergeHeaders(field, saved, raw string) (string, error) {
	if raw == "" || raw == saved {
		return raw, nil
	}
	var patch map[string]*string
	if err := json.Unmarshal([]byte(raw), &patch); err != nil {
		return raw, nil
	}
	merged := map[string]string{}
	if saved != "" {
		_ = json.Unmarshal([]byte(saved), &merged)
	}
	deleteName := func(name string) {
		for savedName := range merged {
			if strings.EqualFold(name, savedName) {
				delete(merged, savedName)
			}
		}
	}
	for name, value := range patch {
		if value == nil {
			deleteName(name)
		}
	}
	set := make(map[string]string, len(patch))
	for name, value := range patch {
		if value == nil {
			continue
		}
		lower := strings.ToLower(name)
		if _, ok := set[lower]; ok {
			return "", destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{{
				Field: fmt.Sprintf("%s.%s", field, name),
				Type:  "invalid",
			}})
		}
		set[lower] = name
		deleteName(name)
		merged[name] = *value
	}
	if len(merged) == 0 {
		return "", nil
	}
	out, err := json.Marshal(merged)
	if err != nil {
		return raw, nil
	}
	return string(out), nil
}

// rotateSecret handles secret rotation and returns clean credentials
func (d *WebhookDestination) rotateSecret(origDest *models.Destination, opts *destregistry.PreprocessDestinationOpts) (map[string]string, error) {
	if origDest == nil {
		return nil, destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{
			{
				Field: "credentials.rotate_secret",
				Type:  "invalid",
			},
		})
	}

	if origDest.Credentials["secret"] == "" {
		return nil, destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{
			{
				Field: "credentials.secret",
				Type:  "required",
			},
		})
	}

	creds := make(map[string]string)

	// Store the current secret as the previous secret
	creds["previous_secret"] = origDest.Credentials["secret"]

	// Generate a new secret
	secret, err := d.generateSignatureSecret()
	if err != nil {
		return nil, err
	}
	creds["secret"] = secret

	// Keep custom invalidation time if provided, otherwise set default.
	// The merged credentials can't tell us whether the caller sent the
	// field — the raw request credentials can.
	if invalidAt := opts.Request.Credentials["previous_secret_invalid_at"]; invalidAt != "" {
		creds["previous_secret_invalid_at"] = invalidAt
	} else {
		creds["previous_secret_invalid_at"] = time.Now().Add(24 * time.Hour).Format(time.RFC3339)
	}

	return creds, nil
}

// updateSecret handles non-rotation updates and returns clean credentials
func (d *WebhookDestination) updateSecret(newDest, origDest *models.Destination, opts *destregistry.PreprocessDestinationOpts) (map[string]string, error) {
	creds := make(map[string]string)

	if opts.Role != "admin" {
		// For tenants, first check if they're trying to modify any credential fields
		if origDest != nil && origDest.Credentials != nil {
			// Updating existing destination - must match original values
			if newDest.Credentials["secret"] != "" && newDest.Credentials["secret"] != origDest.Credentials["secret"] {
				return nil, destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{
					{
						Field: "credentials.secret",
						Type:  "forbidden",
					},
				})
			}
			if newDest.Credentials["previous_secret"] != "" && newDest.Credentials["previous_secret"] != origDest.Credentials["previous_secret"] {
				return nil, destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{
					{
						Field: "credentials.previous_secret",
						Type:  "forbidden",
					},
				})
			}
			if newDest.Credentials["previous_secret_invalid_at"] != "" && newDest.Credentials["previous_secret_invalid_at"] != origDest.Credentials["previous_secret_invalid_at"] {
				return nil, destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{
					{
						Field: "credentials.previous_secret_invalid_at",
						Type:  "forbidden",
					},
				})
			}
			// Copy original values
			for _, key := range []string{"secret", "previous_secret", "previous_secret_invalid_at"} {
				if value := origDest.Credentials[key]; value != "" {
					creds[key] = value
				}
			}
		} else {
			// First time creation - can't set any credentials
			if newDest.Credentials["secret"] != "" {
				return nil, destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{
					{
						Field: "credentials.secret",
						Type:  "forbidden",
					},
				})
			}
			if newDest.Credentials["previous_secret"] != "" {
				return nil, destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{
					{
						Field: "credentials.previous_secret",
						Type:  "forbidden",
					},
				})
			}
			if newDest.Credentials["previous_secret_invalid_at"] != "" {
				return nil, destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{
					{
						Field: "credentials.previous_secret_invalid_at",
						Type:  "forbidden",
					},
				})
			}
		}
	} else {
		// Admin can set any values
		for _, key := range []string{"secret", "previous_secret", "previous_secret_invalid_at"} {
			if value := newDest.Credentials[key]; value != "" {
				creds[key] = value
			}
		}
	}

	return creds, nil
}

// ensureInitializedCredentials ensures credentials are initialized for new destinations
func (d *WebhookDestination) ensureInitializedCredentials(creds map[string]string) (map[string]string, error) {
	// If there are any credentials already, return them as is
	if creds["secret"] != "" || creds["previous_secret"] != "" || creds["previous_secret_invalid_at"] != "" {
		return creds, nil
	}

	// Otherwise generate a new secret
	secret, err := d.generateSignatureSecret()
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"secret": secret,
	}, nil
}

// validateAndSanitizeCredentials performs final validation and cleanup
func (d *WebhookDestination) validateAndSanitizeCredentials(creds map[string]string) (map[string]string, error) {
	// Set default previous_secret_invalid_at if previous_secret is set but invalid_at is not
	if creds["previous_secret"] != "" && creds["previous_secret_invalid_at"] == "" {
		creds["previous_secret_invalid_at"] = time.Now().Add(24 * time.Hour).Format(time.RFC3339)
	}

	// Clean up any extra fields
	cleanCreds := make(map[string]string)
	for _, key := range []string{"secret", "previous_secret", "previous_secret_invalid_at"} {
		if value := creds[key]; value != "" {
			cleanCreds[key] = value
		}
	}

	return cleanCreds, nil
}

// Preprocess sets a default secret if one isn't provided and handles secret rotation
func (d *WebhookDestination) Preprocess(newDestination *models.Destination, originalDestination *models.Destination, opts *destregistry.PreprocessDestinationOpts) error {
	// Initialize credentials if nil
	if newDestination.Credentials == nil {
		newDestination.Credentials = make(map[string]string)
	}

	// Both header maps merge header by header; see mergeHeaders.
	var savedConfigHeaders, savedCredentialHeaders string
	if originalDestination != nil {
		savedConfigHeaders = originalDestination.Config[customHeadersKey]
		savedCredentialHeaders = originalDestination.Credentials[customHeadersKey]
	}
	if raw, ok := newDestination.Config[customHeadersKey]; ok {
		merged, err := mergeHeaders("config."+customHeadersKey, savedConfigHeaders, raw)
		if err != nil {
			return err
		}
		if merged != "" {
			newDestination.Config[customHeadersKey] = merged
		} else {
			delete(newDestination.Config, customHeadersKey)
		}
	}
	// credentials.custom_headers is tenant-editable and independent of the
	// signing secret, which the handling below rebuilds; it's added back after.
	credentialHeaders, err := mergeHeaders("credentials."+customHeadersKey, savedCredentialHeaders, newDestination.Credentials[customHeadersKey])
	if err != nil {
		return err
	}

	// Get clean credentials based on operation type
	var cleanCredentials map[string]string
	if isTruthy(newDestination.Credentials["rotate_secret"]) {
		cleanCredentials, err = d.rotateSecret(originalDestination, opts)
	} else {
		cleanCredentials, err = d.updateSecret(newDestination, originalDestination, opts)
		// For new destinations, ensure credentials are initialized if needed
		if err == nil && originalDestination == nil {
			cleanCredentials, err = d.ensureInitializedCredentials(cleanCredentials)
		}
	}
	if err != nil {
		return err
	}

	// Final validation and sanitization
	cleanCredentials, err = d.validateAndSanitizeCredentials(cleanCredentials)
	if err != nil {
		return err
	}

	if credentialHeaders != "" {
		cleanCredentials[customHeadersKey] = credentialHeaders
	}

	newDestination.Credentials = cleanCredentials
	return nil
}

type WebhookPublisher struct {
	*destregistry.BasePublisher
	httpClient           *http.Client
	url                  string
	headerPrefix         string
	eventIDHeader        headerConfig
	signatureHeader      headerConfig
	timestampHeader      headerConfig
	topicHeader          headerConfig
	timestampFormat      string
	secrets              []WebhookSecret
	sm                   *SignatureManager
	primary              headerSet
	compat               *compatSignature
	compatSM             *SignatureManager
	customHeaders        map[string]string
	credentialHeaders    map[string]string
	maxResponseBodyBytes int
	respectRetryAfter    bool
	retryAfterMax        time.Duration
	// bodyString is set when a template reads the body as a string, so Format
	// builds one. Otherwise the body is signed from its bytes.
	bodyString bool
}

func (p *WebhookPublisher) Close() error {
	p.BasePublisher.StartClose()
	return nil
}

func (p *WebhookPublisher) Publish(ctx context.Context, event *models.Event) (*destregistry.Delivery, error) {
	if err := p.BasePublisher.StartPublish(); err != nil {
		return nil, err
	}
	defer p.BasePublisher.FinishPublish()

	httpReq, err := p.Format(ctx, event)
	if err != nil {
		return destregistry.NewFormatError("webhook", "", err)
	}

	result := ExecuteHTTPRequest(ctx, p.httpClient, httpReq, "webhook", p.maxResponseBodyBytes)
	if p.respectRetryAfter {
		applyRetryAfter(result, p.retryAfterMax, time.Now())
	}
	return result.Delivery, result.Error
}

// Format is a helper function to format the event data into an HTTP request.
func (p *WebhookPublisher) Format(ctx context.Context, event *models.Event) (*http.Request, error) {
	now := time.Now()
	rawBody := []byte(event.Data)

	if len(p.credentialHeaders) > 0 {
		names := make([]string, 0, len(p.credentialHeaders))
		for name := range p.credentialHeaders {
			names = append(names, name)
		}
		ctx = context.WithValue(ctx, credentialHeaderNamesKey{}, names)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", p.url, bytes.NewBuffer(rawBody))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")

	// Add custom headers FIRST (so metadata can override if there's a conflict)
	for key, value := range p.customHeaders {
		req.Header.Set(key, value)
	}
	for key, value := range p.credentialHeaders {
		req.Header.Set(key, value)
	}

	payload := SignaturePayload{
		EventID:   event.ID,
		Topic:     event.Topic,
		Timestamp: now,
	}
	if p.bodyString {
		payload.Body = string(rawBody)
	}

	// Compat headers go on before the primary ones so the primary scheme wins
	// on a name conflict.
	if p.compatSM != nil {
		if err := p.compat.apply(req, p.compatSM, payload, rawBody); err != nil {
			return nil, err
		}
	}

	// Get merged metadata (system + event metadata) using BasePublisher
	metadata := p.BasePublisher.MakeMetadata(event, now)

	// Add headers from metadata. Known system headers respect their configured
	// directive (disabled -> skip, custom name -> pin, default -> <prefix>+key);
	// unknown metadata keys always use the prefix.
	for key, value := range metadata {
		name, ok := p.resolveMetadataHeaderName(key)
		if !ok {
			continue
		}
		// Delivery and event metadata may override the system timestamp; only
		// the system value is reformatted.
		if key == "timestamp" && value == now.UTC().Format(time.RFC3339) {
			switch p.timestampFormat {
			case TimestampFormatUnix:
				value = strconv.FormatInt(now.Unix(), 10)
			case TimestampFormatISO8601MilliNoOffset:
				value = now.UTC().Format(TimestampLayoutISO8601MilliNoOffset)
			}
		}
		req.Header.Set(name, value)
	}

	if err := p.primary.apply(req, p.sm, payload, rawBody); err != nil {
		return nil, err
	}

	return req, nil
}

// resolveMetadataHeaderName returns the header name to use for a metadata key
// and whether it should be emitted. Known system keys (event-id, timestamp,
// topic) follow their configured directive; unknown keys always use the prefix.
func (p *WebhookPublisher) resolveMetadataHeaderName(key string) (string, bool) {
	var cfg headerConfig
	switch key {
	case "event-id":
		cfg = p.eventIDHeader
	case "timestamp":
		cfg = p.timestampHeader
	case "topic":
		cfg = p.topicHeader
	default:
		return p.headerPrefix + key, true
	}
	if cfg.disabled {
		return "", false
	}
	return resolveHeaderName(cfg, p.headerPrefix, key), true
}

// resolveHeaderName returns the pinned custom name when set, otherwise the
// default "<prefix>" + key.
func resolveHeaderName(cfg headerConfig, prefix, key string) string {
	if cfg.name != "" {
		return cfg.name
	}
	return prefix + key
}

// generateSignatureSecret creates a cryptographically secure random secret using the configured template.
// The default template produces a 64-character hex string (32 random bytes).
func (d *WebhookDestination) generateSignatureSecret() (string, error) {
	randomBytes := make([]byte, 32)
	if _, err := rand.Read(randomBytes); err != nil {
		return "", fmt.Errorf("failed to generate random bytes: %w", err)
	}

	alphanumeric, err := randomAlphanumeric(32)
	if err != nil {
		return "", err
	}

	return d.renderSigningSecret(signingSecretTemplateData{
		RandomHex:          hex.EncodeToString(randomBytes),
		RandomBase64:       base64.StdEncoding.EncodeToString(randomBytes),
		RandomAlphanumeric: alphanumeric,
	})
}

// sampleSigningSecretData covers the full alphabet of each generated value,
// so a template rendered with it decodes only if every generated secret would.
var sampleSigningSecretData = signingSecretTemplateData{
	RandomHex:          strings.Repeat("0123456789abcdef", 4),
	RandomBase64:       base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xfb, 0xff, 0xbf}, 11)[:32]), // "+/+/…", padded
	RandomAlphanumeric: "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdef",
}

func (d *WebhookDestination) renderSigningSecret(data signingSecretTemplateData) (string, error) {
	var buf bytes.Buffer
	if err := d.signingSecretTemplate.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("failed to execute signing secret template: %w", err)
	}
	return buf.String(), nil
}

const alphanumericChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

func randomAlphanumeric(n int) (string, error) {
	result := make([]byte, n)
	for i := range result {
		idx, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphanumericChars))))
		if err != nil {
			return "", fmt.Errorf("failed to generate random alphanumeric: %w", err)
		}
		result[i] = alphanumericChars[idx.Int64()]
	}
	return string(result), nil
}

// GetEncoder returns the appropriate SignatureEncoder for the given encoding
func GetEncoder(encoding string) SignatureEncoder {
	switch encoding {
	case "base64":
		return Base64Encoder{}
	case "hex":
		return HexEncoder{}
	default:
		return HexEncoder{} // default to hex
	}
}

// GetAlgorithm returns the appropriate SigningAlgorithm for the given algorithm name
func GetAlgorithm(algorithm string) SigningAlgorithm {
	switch algorithm {
	case "hmac-sha1":
		return NewHmacSHA1()
	case "hmac-sha256":
		return NewHmacSHA256()
	default:
		return NewHmacSHA256() // default to hmac-sha256
	}
}

// isTruthy checks if a string value represents a truthy value
func isTruthy(value string) bool {
	switch strings.ToLower(value) {
	case "true", "1", "on", "yes":
		return true
	default:
		return false
	}
}
