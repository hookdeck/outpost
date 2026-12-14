package config

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/hookdeck/outpost/internal/netguard"
	"github.com/hookdeck/outpost/internal/proxychain"
)

// Validate checks if the configuration is valid
func (c *Config) Validate(flags Flags) error {
	// Reset validated state
	c.validated = false

	// Validate each component
	if err := c.validateService(flags); err != nil {
		return err
	}

	if err := c.validateRedis(); err != nil {
		return err
	}

	if err := c.validateLogStorage(); err != nil {
		return err
	}

	if err := c.validateMQs(); err != nil {
		return err
	}

	if err := c.validatePublishMQ(); err != nil {
		return err
	}

	if err := c.validateAESEncryptionSecret(); err != nil {
		return err
	}

	if err := c.validatePortal(); err != nil {
		return err
	}

	if err := c.validateDestinations(); err != nil {
		return err
	}

	if err := c.validateDeploymentID(); err != nil {
		return err
	}

	if err := c.OpenTelemetry.Validate(); err != nil {
		return err
	}

	if err := c.validateMaxEventSize(); err != nil {
		return err
	}

	if err := c.validateRetryConfiguration(); err != nil {
		return err
	}

	if err := c.validateAlert(); err != nil {
		return err
	}

	if err := c.Supervisor.validate(); err != nil {
		return err
	}

	if err := c.validateMCP(); err != nil {
		return err
	}

	// Mark as validated if we get here
	c.validated = true
	return nil
}

// validateAlert rejects malformed alert config (non-numeric or out-of-range
// consecutive_failure_count / exhausted_retries_window_seconds) at startup.
func (c *Config) validateAlert() error {
	if _, err := c.Alert.ToConfig(); err != nil {
		return err
	}
	return nil
}

// validateService validates the service configuration
func (c *Config) validateService(flags Flags) error {
	// Parse service type from flag & env
	flagService, err := ServiceTypeFromString(flags.Service)
	if err != nil {
		return err
	}

	configService, err := c.GetService()
	if err != nil {
		return err
	}

	// If service is set in config, it must match flag (unless flag is empty)
	if c.Service != "" && flags.Service != "" && configService != flagService {
		return ErrMismatchedServiceType
	}

	// If no service set in config, use flag value
	if c.Service == "" {
		c.Service = flags.Service
	}

	return nil
}

// validateRedis validates the Redis configuration
func (c *Config) validateRedis() error {
	if c.Redis.Host == "" {
		return ErrMissingRedis
	}
	if c.Redis.PoolSize < 0 {
		return ErrInvalidRedisPoolSize
	}
	return nil
}

// validateLogStorage validates the ClickHouse / PG configuration
func (c *Config) validateLogStorage() error {
	if c.ClickHouse.Addr == "" && c.PostgresURL == "" {
		return ErrMissingLogStorage
	}
	if c.ClickHouse.Addr != "" {
		if c.ClickHouse.MaxOpenConns < 0 {
			return fmt.Errorf("config validation error: clickhouse.max_open_conns must not be negative, got %d", c.ClickHouse.MaxOpenConns)
		}
		if c.ClickHouse.DialTimeoutSeconds < 1 {
			return fmt.Errorf("config validation error: clickhouse.dial_timeout_seconds must be at least 1, got %d", c.ClickHouse.DialTimeoutSeconds)
		}
		if c.ClickHouse.ReadTimeoutSeconds < 1 {
			return fmt.Errorf("config validation error: clickhouse.read_timeout_seconds must be at least 1, got %d", c.ClickHouse.ReadTimeoutSeconds)
		}
		if c.ClickHouse.IdleCloseSeconds < 1 {
			return fmt.Errorf("config validation error: clickhouse.idle_close_seconds must be at least 1, got %d", c.ClickHouse.IdleCloseSeconds)
		}
	}
	return nil
}

// validateMQs validates the MQs configuration
func (c *Config) validateMQs() error {
	ctx := context.Background()

	// Check delivery queue
	deliveryConfig, err := c.MQs.ToQueueConfig(ctx, "deliverymq")
	if err != nil {
		return fmt.Errorf("failed to validate delivery queue config: %w", err)
	}
	if deliveryConfig == nil {
		return ErrMissingMQs
	}

	// Check log queue
	logConfig, err := c.MQs.ToQueueConfig(ctx, "logmq")
	if err != nil {
		return fmt.Errorf("failed to validate log queue config: %w", err)
	}
	if logConfig == nil {
		return ErrMissingMQs
	}

	return nil
}

// validatePublishMQ validates the optional publish MQ configuration
func (c *Config) validatePublishMQ() error {
	if err := c.PublishMQ.Validate(); err != nil {
		return fmt.Errorf("failed to validate publish queue config: %w", err)
	}
	if c.PublishMaxRedeliveries < -1 {
		return ErrInvalidPublishMaxRedeliveries
	}
	return nil
}

// validateAESEncryptionSecret validates the AES encryption secret
func (c *Config) validateAESEncryptionSecret() error {
	if c.AESEncryptionSecret == "" {
		return ErrMissingAESSecret
	}
	return nil
}

// validatePortalProxyURL validates the portal proxy URL if set
func (c *Config) validatePortal() error {
	if c.Portal.ProxyURL != "" {
		if _, err := url.Parse(c.Portal.ProxyURL); err != nil {
			return ErrInvalidPortalProxyURL
		}
	}
	return nil
}

// validateDestinations fails boot on a malformed proxy chain so a bad hop
// never reaches the delivery path, and on an EventBridge source that AWS
// would reject on every publish.
func (c *Config) validateDestinations() error {
	if _, err := proxychain.Parse(c.Destinations.ProxyURL); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidDestinationsProxyURL, err)
	}
	if _, err := proxychain.Parse(c.Destinations.Webhook.ProxyURL); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidWebhookProxyURL, err)
	}
	if _, err := netguard.ParseAllowlist(c.Destinations.PrivateAddressAllowlist); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidPrivateAddressAllowlist, err)
	}
	switch source := c.Destinations.AWSEventBridge.Source; {
	case source == "":
		return fmt.Errorf("%w: DESTINATIONS_AWS_EVENTBRIDGE_SOURCE must not be empty", ErrInvalidAWSEventBridgeSource)
	case strings.HasPrefix(source, "aws."):
		return fmt.Errorf("%w: DESTINATIONS_AWS_EVENTBRIDGE_SOURCE must not start with 'aws.'", ErrInvalidAWSEventBridgeSource)
	}
	return nil
}

// validateDeploymentID validates the deployment ID format
// Empty string is allowed (optional field)
// If provided, must contain only alphanumeric characters, hyphens, and underscores
// Maximum length is 64 characters to prevent excessive key sizes
func (c *Config) validateDeploymentID() error {
	if c.DeploymentID == "" {
		return nil
	}

	// Check length
	if len(c.DeploymentID) > 64 {
		return ErrInvalidDeploymentID
	}

	// Check format: alphanumeric, hyphens, and underscores only
	matched, err := regexp.MatchString(`^[a-zA-Z0-9_-]+$`, c.DeploymentID)
	if err != nil {
		return fmt.Errorf("failed to validate deployment_id: %w", err)
	}
	if !matched {
		return ErrInvalidDeploymentID
	}

	return nil
}

// validateRetryConfiguration validates and adjusts the retry configuration
func (c *Config) validateRetryConfiguration() error {
	for i, seconds := range c.RetrySchedule {
		if seconds < 1 {
			return fmt.Errorf("config validation error: retry_schedule entries must be at least 1 second, got %d at index %d", seconds, i)
		}
	}
	if len(c.RetrySchedule) == 0 && c.RetryIntervalSeconds < 1 {
		return fmt.Errorf("config validation error: retry_interval_seconds must be at least 1, got %d", c.RetryIntervalSeconds)
	}
	if c.RetryPollBackoffMs < 0 {
		return fmt.Errorf("config validation error: retry_poll_backoff_ms must not be negative, got %d", c.RetryPollBackoffMs)
	}
	if c.RetryMaxConcurrency < 0 {
		return fmt.Errorf("config validation error: retry_max_concurrency must not be negative, got %d", c.RetryMaxConcurrency)
	}
	if c.LogWriteRetrySeconds < 0 {
		return fmt.Errorf("config validation error: log_write_retry_seconds must not be negative, got %d", c.LogWriteRetrySeconds)
	}
	if int64(c.LogWriteRetrySeconds) > math.MaxInt64/int64(time.Second) {
		return fmt.Errorf("config validation error: log_write_retry_seconds exceeds maximum duration")
	}
	if c.LogWriteRetrySeconds > 0 && c.LogBatchSize <= 0 {
		return fmt.Errorf("config validation error: log_batch_size must be positive when log write retries are enabled")
	}
	if c.RetryMaxReceiveCount < 1 {
		return fmt.Errorf("config validation error: retry_max_receive_count must be at least 1, got %d", c.RetryMaxReceiveCount)
	}
	if c.RetryLookupBatchSize < 0 || c.RetryLookupBatchSize > 100 {
		return fmt.Errorf("config validation error: retry_lookup_batch_size must be between 0 and 100, got %d", c.RetryLookupBatchSize)
	}
	if c.RetryLookupBatchSize > 1 && c.RetryLookupBatchWaitMs < 1 {
		return fmt.Errorf("config validation error: retry_lookup_batch_wait_ms must be at least 1, got %d", c.RetryLookupBatchWaitMs)
	}
	// If retry_schedule is provided, override retry_max_limit to match schedule length
	if len(c.RetrySchedule) > 0 {
		c.RetryMaxLimit = len(c.RetrySchedule)
	}
	return nil
}

func (c *Config) validateMaxEventSize() error {
	if c.MaxEventSizeBytes < 0 {
		return fmt.Errorf("config validation error: max_event_size_bytes must not be negative, got %d", c.MaxEventSizeBytes)
	}
	return nil
}
