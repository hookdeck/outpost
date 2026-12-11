package config_test

import (
	"testing"

	"github.com/hookdeck/outpost/internal/config"
	"github.com/stretchr/testify/assert"
)

// validConfig returns a config with all required fields set
func validConfig() *config.Config {
	c := &config.Config{}
	c.InitDefaults()

	// Override only what's needed for validation
	// c.ClickHouse.Addr = "localhost:9000"
	c.PostgresURL = "postgres://postgres:postgres@localhost:5432/postgres"
	c.MQs.RabbitMQ.ServerURL = "amqp://localhost:5672"
	c.AESEncryptionSecret = "secret"

	return c
}

func TestValidateService(t *testing.T) {
	tests := []struct {
		name    string
		config  *config.Config
		flags   config.Flags
		wantErr error
	}{
		{
			name: "empty service takes flag value",
			config: func() *config.Config {
				c := validConfig()
				c.Service = ""
				return c
			}(),
			flags: config.Flags{
				Service: "api",
			},
			wantErr: nil,
		},
		{
			name: "matching service types",
			config: func() *config.Config {
				c := validConfig()
				c.Service = "api"
				return c
			}(),
			flags: config.Flags{
				Service: "api",
			},
			wantErr: nil,
		},
		{
			name: "config service with empty flag service is valid",
			config: func() *config.Config {
				c := validConfig()
				c.Service = "api"
				return c
			}(),
			flags: config.Flags{
				Service: "",
			},
			wantErr: nil,
		},
		{
			name: "mismatched service types",
			config: func() *config.Config {
				c := validConfig()
				c.Service = "api"
				return c
			}(),
			flags: config.Flags{
				Service: "delivery",
			},
			wantErr: config.ErrMismatchedServiceType,
		},
		{
			name: "invalid service type in flag",
			config: func() *config.Config {
				c := validConfig()
				c.Service = ""
				return c
			}(),
			flags: config.Flags{
				Service: "invalid",
			},
			wantErr: config.ErrInvalidServiceType,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.config.Validate(tt.flags)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
				// If no error, check that service was set correctly
				if tt.config.Service == "" {
					assert.Equal(t, tt.flags.Service, tt.config.Service)
				}
			}
		})
	}
}

func TestRedis(t *testing.T) {
	tests := []struct {
		name    string
		config  *config.Config
		wantErr error
	}{
		{
			name:    "valid redis config",
			config:  validConfig(),
			wantErr: nil,
		},
		{
			name: "missing redis config",
			config: func() *config.Config {
				c := validConfig()
				c.Redis = config.RedisConfig{}
				return c
			}(),
			wantErr: config.ErrMissingRedis,
		},
		{
			name: "missing redis host",
			config: func() *config.Config {
				c := validConfig()
				c.Redis.Host = ""
				return c
			}(),
			wantErr: config.ErrMissingRedis,
		},
		{
			name: "custom redis pool size",
			config: func() *config.Config {
				c := validConfig()
				c.Redis.PoolSize = 100
				return c
			}(),
			wantErr: nil,
		},
		{
			name: "negative redis pool size",
			config: func() *config.Config {
				c := validConfig()
				c.Redis.PoolSize = -1
				return c
			}(),
			wantErr: config.ErrInvalidRedisPoolSize,
		},
		{
			name: "negative publish max redeliveries",
			config: func() *config.Config {
				c := validConfig()
				c.PublishMaxRedeliveries = -2
				return c
			}(),
			wantErr: config.ErrInvalidPublishMaxRedeliveries,
		},
		{
			name: "zero max concurrency bytes",
			config: func() *config.Config {
				c := validConfig()
				c.PublishMaxConcurrencyBytes = 0
				c.DeliveryMaxConcurrencyBytes = 0
				return c
			}(),
			wantErr: nil,
		},
		{
			name: "positive max concurrency bytes",
			config: func() *config.Config {
				c := validConfig()
				c.PublishMaxConcurrencyBytes = 64 << 20
				c.DeliveryMaxConcurrencyBytes = 256 << 20
				return c
			}(),
			wantErr: nil,
		},
		{
			name: "negative publish max concurrency bytes",
			config: func() *config.Config {
				c := validConfig()
				c.PublishMaxConcurrencyBytes = -1
				return c
			}(),
			wantErr: config.ErrInvalidPublishMaxConcurrencyBytes,
		},
		{
			name: "negative delivery max concurrency bytes",
			config: func() *config.Config {
				c := validConfig()
				c.DeliveryMaxConcurrencyBytes = -1
				return c
			}(),
			wantErr: config.ErrInvalidDeliveryMaxConcurrencyBytes,
		},
		{
			name: "negative log max concurrency bytes",
			config: func() *config.Config {
				c := validConfig()
				c.LogMaxConcurrencyBytes = -1
				return c
			}(),
			wantErr: config.ErrInvalidLogMaxConcurrencyBytes,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.config.Validate(config.Flags{})
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// func TestClickHouse(t *testing.T) {
// 	tests := []struct {
// 		name    string
// 		config  *config.Config
// 		wantErr error
// 	}{
// 		{
// 			name:    "valid clickhouse config",
// 			config:  validConfig(),
// 			wantErr: nil,
// 		},
// 		{
// 			name: "missing storage config",
// 			config: func() *config.Config {
// 				c := validConfig()
// 				c.ClickHouse = config.ClickHouseConfig{}
// 				c.PostgresURL = ""
// 				return c
// 			}(),
// 			wantErr: config.ErrMissingLogStorage,
// 		},
// 	}

// 	for _, tt := range tests {
// 		t.Run(tt.name, func(t *testing.T) {
// 			err := tt.config.Validate(config.Flags{})
// 			if tt.wantErr != nil {
// 				assert.ErrorIs(t, err, tt.wantErr)
// 			} else {
// 				assert.NoError(t, err)
// 			}
// 		})
// 	}
// }

func TestMQs(t *testing.T) {
	tests := []struct {
		name    string
		config  *config.Config
		wantErr error
	}{
		{
			name:    "valid mqs config",
			config:  validConfig(),
			wantErr: nil,
		},
		{
			name: "missing mqs config",
			config: func() *config.Config {
				c := validConfig()
				c.MQs = &config.MQsConfig{}
				return c
			}(),
			wantErr: config.ErrMissingMQs,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.config.Validate(config.Flags{})
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestMisc(t *testing.T) {
	tests := []struct {
		name    string
		config  *config.Config
		wantErr error
	}{
		{
			name:    "valid aes secret",
			config:  validConfig(),
			wantErr: nil,
		},
		{
			name: "missing aes secret",
			config: func() *config.Config {
				c := validConfig()
				c.AESEncryptionSecret = ""
				return c
			}(),
			wantErr: config.ErrMissingAESSecret,
		},
		{
			name:    "valid portal proxy url",
			config:  validConfig(),
			wantErr: nil,
		},
		{
			name: "empty portal proxy url is valid",
			config: func() *config.Config {
				c := validConfig()
				c.Portal.ProxyURL = ""
				return c
			}(),
			wantErr: nil,
		},
		{
			name: "invalid portal proxy url",
			config: func() *config.Config {
				c := validConfig()
				c.Portal.ProxyURL = "://invalid"
				return c
			}(),
			wantErr: config.ErrInvalidPortalProxyURL,
		},
		{
			name: "webhook proxy chain is valid",
			config: func() *config.Config {
				c := validConfig()
				c.Destinations.Webhook.ProxyURL = "http://user:pass@a:10000 https://b:8443"
				return c
			}(),
			wantErr: nil,
		},
		{
			name: "invalid webhook proxy url",
			config: func() *config.Config {
				c := validConfig()
				c.Destinations.Webhook.ProxyURL = "://invalid"
				return c
			}(),
			wantErr: config.ErrInvalidWebhookProxyURL,
		},
		{
			name: "socks5 webhook proxy url is rejected",
			config: func() *config.Config {
				c := validConfig()
				c.Destinations.Webhook.ProxyURL = "socks5://a:1080"
				return c
			}(),
			wantErr: config.ErrInvalidWebhookProxyURL,
		},
		{
			name: "custom EventBridge source is valid",
			config: func() *config.Config {
				c := validConfig()
				c.Destinations.AWSEventBridge.Source = "com.example.app"
				return c
			}(),
			wantErr: nil,
		},
		{
			name: "empty EventBridge source is rejected",
			config: func() *config.Config {
				c := validConfig()
				c.Destinations.AWSEventBridge.Source = ""
				return c
			}(),
			wantErr: config.ErrInvalidAWSEventBridgeSource,
		},
		{
			name: "EventBridge source with the reserved aws. prefix is rejected",
			config: func() *config.Config {
				c := validConfig()
				c.Destinations.AWSEventBridge.Source = "aws.events"
				return c
			}(),
			wantErr: config.ErrInvalidAWSEventBridgeSource,
		},
		{
			name: "destinations proxy chain is valid",
			config: func() *config.Config {
				c := validConfig()
				c.Destinations.ProxyURL = "http://user:pass@a:10000 https://b:8443"
				return c
			}(),
			wantErr: nil,
		},
		{
			name: "invalid destinations proxy url",
			config: func() *config.Config {
				c := validConfig()
				c.Destinations.ProxyURL = "http://a:10000 socks5://b:1080"
				return c
			}(),
			wantErr: config.ErrInvalidDestinationsProxyURL,
		},
		{
			name: "publish proxy chain is valid",
			config: func() *config.Config {
				c := validConfig()
				c.PublishMQ.RabbitMQ.ServerURL = "amqp://broker:5672"
				c.PublishMQ.ProxyURL = "http://user:pass@a:10000 https://b:8443"
				return c
			}(),
			wantErr: nil,
		},
		{
			name: "invalid publish proxy url",
			config: func() *config.Config {
				c := validConfig()
				c.PublishMQ.RabbitMQ.ServerURL = "amqp://broker:5672"
				c.PublishMQ.ProxyURL = "socks5://a:1080"
				return c
			}(),
			wantErr: config.ErrInvalidPublishProxyURL,
		},
		{
			name: "invalid publish proxy url with a non-rabbitmq provider",
			config: func() *config.Config {
				c := validConfig()
				c.PublishMQ.GCPPubSub.Project = "p"
				c.PublishMQ.ProxyURL = "://invalid"
				return c
			}(),
			wantErr: config.ErrInvalidPublishProxyURL,
		},
		{
			name: "webhook compat signature is valid",
			config: func() *config.Config {
				c := validConfig()
				c.Destinations.Webhook.Compat.SignatureHeaderName = "webhook-signature"
				c.Destinations.Webhook.Compat.Headers = config.HeaderTemplates{"webhook-id": "{{.EventID}}"}
				return c
			}(),
			wantErr: nil,
		},
		{
			name: "webhook compat signature is valid in standard mode",
			config: func() *config.Config {
				c := validConfig()
				c.Destinations.Webhook.Mode = "standard"
				c.Destinations.Webhook.Compat.SignatureHeaderName = "x-legacy-signature"
				return c
			}(),
			wantErr: nil,
		},
		{
			name: "webhook compat options are ignored without a signature header name",
			config: func() *config.Config {
				c := validConfig()
				c.Destinations.Webhook.Mode = "standard"
				c.Destinations.Webhook.Compat.SignatureEncoding = "base64"
				return c
			}(),
			wantErr: nil,
		},
		{
			name: "empty deployment id is valid",
			config: func() *config.Config {
				c := validConfig()
				c.DeploymentID = ""
				return c
			}(),
			wantErr: nil,
		},
		{
			name: "valid deployment id with alphanumeric",
			config: func() *config.Config {
				c := validConfig()
				c.DeploymentID = "deployment123"
				return c
			}(),
			wantErr: nil,
		},
		{
			name: "valid deployment id with hyphens and underscores",
			config: func() *config.Config {
				c := validConfig()
				c.DeploymentID = "deployment_123-abc"
				return c
			}(),
			wantErr: nil,
		},
		{
			name: "invalid deployment id with colon",
			config: func() *config.Config {
				c := validConfig()
				c.DeploymentID = "deployment:123"
				return c
			}(),
			wantErr: config.ErrInvalidDeploymentID,
		},
		{
			name: "invalid deployment id with asterisk",
			config: func() *config.Config {
				c := validConfig()
				c.DeploymentID = "deployment*"
				return c
			}(),
			wantErr: config.ErrInvalidDeploymentID,
		},
		{
			name: "invalid deployment id with braces",
			config: func() *config.Config {
				c := validConfig()
				c.DeploymentID = "deployment{123}"
				return c
			}(),
			wantErr: config.ErrInvalidDeploymentID,
		},
		{
			name: "invalid deployment id exceeds max length",
			config: func() *config.Config {
				c := validConfig()
				c.DeploymentID = "a123456789012345678901234567890123456789012345678901234567890123456"
				return c
			}(),
			wantErr: config.ErrInvalidDeploymentID,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.config.Validate(config.Flags{})
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOpenTelemetry(t *testing.T) {
	tests := []struct {
		name    string
		config  *config.Config
		wantErr error
	}{
		{
			name:    "empty config is valid",
			config:  validConfig(),
			wantErr: nil,
		},
		{
			name: "valid grpc protocol",
			config: func() *config.Config {
				c := validConfig()
				c.OpenTelemetry = config.OpenTelemetryConfig{
					ServiceName: "test",
					Traces: config.OpenTelemetryTypeConfig{
						Protocol: "grpc",
					},
				}
				return c
			}(),
			wantErr: nil,
		},
		{
			name: "valid http protocol",
			config: func() *config.Config {
				c := validConfig()
				c.OpenTelemetry = config.OpenTelemetryConfig{
					ServiceName: "test",
					Traces: config.OpenTelemetryTypeConfig{
						Protocol: "http",
					},
				}
				return c
			}(),
			wantErr: nil,
		},
		{
			name: "invalid protocol",
			config: func() *config.Config {
				c := validConfig()
				c.OpenTelemetry = config.OpenTelemetryConfig{
					ServiceName: "test",
					Traces: config.OpenTelemetryTypeConfig{
						Protocol: "invalid",
					},
				}
				return c
			}(),
			wantErr: config.ErrInvalidOTelProtocol,
		},
		{
			name: "empty service name disables OpenTelemetry",
			config: func() *config.Config {
				c := validConfig()
				c.OpenTelemetry = config.OpenTelemetryConfig{
					ServiceName: "",
					Traces: config.OpenTelemetryTypeConfig{
						Protocol: "invalid", // Even invalid protocol should be ok when disabled
					},
				}
				return c
			}(),
			wantErr: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.config.Validate(config.Flags{})
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
