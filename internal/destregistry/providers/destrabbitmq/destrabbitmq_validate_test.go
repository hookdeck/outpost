package destrabbitmq_test

import (
	"context"
	"maps"
	"strings"
	"testing"

	"github.com/hookdeck/outpost/internal/destregistry"
	"github.com/hookdeck/outpost/internal/destregistry/providers/destrabbitmq"
	"github.com/hookdeck/outpost/internal/util/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRabbitMQDestination_Validate(t *testing.T) {
	t.Parallel()

	validDestination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithType("rabbitmq"),
		testutil.DestinationFactory.WithConfig(map[string]string{
			"server_url": "localhost:5672",
			"exchange":   "test-exchange",
		}),
		testutil.DestinationFactory.WithCredentials(map[string]string{
			"username": "guest",
			"password": "guest",
		}),
	)

	rabbitmqDestination, err := destrabbitmq.New(testutil.Registry.MetadataLoader(), nil)
	require.NoError(t, err)

	t.Run("should validate valid destination", func(t *testing.T) {
		t.Parallel()
		assert.NoError(t, rabbitmqDestination.Validate(context.Background(), &validDestination))
	})

	t.Run("should validate invalid type", func(t *testing.T) {
		t.Parallel()
		dest := validDestination
		dest.Config = maps.Clone(validDestination.Config)
		dest.Credentials = maps.Clone(validDestination.Credentials)
		dest.Type = "invalid"
		err := rabbitmqDestination.Validate(context.Background(), &dest)
		var validationErr *destregistry.ErrDestinationValidation
		assert.ErrorAs(t, err, &validationErr)
		assert.Equal(t, "type", validationErr.Errors[0].Field)
		assert.Equal(t, "invalid_type", validationErr.Errors[0].Type)
	})

	t.Run("should validate missing credentials", func(t *testing.T) {
		t.Parallel()
		dest := validDestination
		dest.Config = maps.Clone(validDestination.Config)
		dest.Credentials = map[string]string{}
		err := rabbitmqDestination.Validate(context.Background(), &dest)
		var validationErr *destregistry.ErrDestinationValidation
		assert.ErrorAs(t, err, &validationErr)
		assert.Contains(t, []string{"credentials.username", "credentials.password"}, validationErr.Errors[0].Field)
		assert.Equal(t, "required", validationErr.Errors[0].Type)
	})

	t.Run("should validate missing server_url", func(t *testing.T) {
		t.Parallel()
		dest := validDestination
		dest.Config = map[string]string{
			"exchange": "test-exchange",
		}
		dest.Credentials = maps.Clone(validDestination.Credentials)
		err := rabbitmqDestination.Validate(context.Background(), &dest)
		var validationErr *destregistry.ErrDestinationValidation
		assert.ErrorAs(t, err, &validationErr)
		assert.Equal(t, "config.server_url", validationErr.Errors[0].Field)
		assert.Equal(t, "required", validationErr.Errors[0].Type)
	})

	t.Run("should accept valid server URLs", func(t *testing.T) {
		t.Parallel()
		validURLs := []string{
			"localhost:5672",
			"127.0.0.1:5672",
			"[::1]:5672",
			// Docker service names
			"rabbitmq:5672",
			"my-rabbitmq:5672",
			// FQDN
			"rabbitmq.example.com:5672",
			"mq.internal.local:5672",
			// Without port
			"rabbitmq.example.com",
			"rabbitmq",
			// IP addresses
			"192.168.1.100:5672",
			"10.0.0.1:5672",
		}
		for _, url := range validURLs {
			t.Run(url, func(t *testing.T) {
				t.Parallel()
				dest := validDestination
				dest.Config = map[string]string{"server_url": url, "exchange": "test-exchange"}
				dest.Credentials = maps.Clone(validDestination.Credentials)
				assert.NoError(t, rabbitmqDestination.Validate(context.Background(), &dest))
			})
		}
	})

	t.Run("should reject invalid server URLs", func(t *testing.T) {
		t.Parallel()
		invalidURLs := []string{
			"",
			"host with spaces:5672",
			"host name:5672",
		}
		for _, url := range invalidURLs {
			t.Run(url, func(t *testing.T) {
				t.Parallel()
				dest := validDestination
				dest.Config = map[string]string{"server_url": url, "exchange": "test-exchange"}
				dest.Credentials = maps.Clone(validDestination.Credentials)
				err := rabbitmqDestination.Validate(context.Background(), &dest)
				assert.Error(t, err)
			})
		}
	})

	t.Run("should validate valid destination without exchange", func(t *testing.T) {
		t.Parallel()
		dest := validDestination
		dest.Config = map[string]string{
			"server_url": "localhost:5672",
		}
		dest.Credentials = maps.Clone(validDestination.Credentials)
		assert.NoError(t, rabbitmqDestination.Validate(context.Background(), &dest))
	})

	t.Run("should validate empty exchange as valid", func(t *testing.T) {
		t.Parallel()
		dest := validDestination
		dest.Config = map[string]string{
			"server_url": "localhost:5672",
			"exchange":   "",
		}
		dest.Credentials = maps.Clone(validDestination.Credentials)
		assert.NoError(t, rabbitmqDestination.Validate(context.Background(), &dest))
	})

	t.Run("should validate tls config values", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			name        string
			tlsValue    string
			shouldError bool
		}{
			{
				name:        "valid true value ('true')",
				tlsValue:    "true",
				shouldError: false,
			},
			{
				name:        "valid true value ('on')",
				tlsValue:    "on",
				shouldError: false,
			},
			{
				name:        "valid false value",
				tlsValue:    "false",
				shouldError: false,
			},
			{
				name:        "invalid value",
				tlsValue:    "yes",
				shouldError: true,
			},
			{
				name:        "empty value",
				tlsValue:    "",
				shouldError: true,
			},
			{
				name:        "case sensitive True",
				tlsValue:    "True",
				shouldError: true,
			},
		}

		for _, tc := range testCases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				dest := validDestination
				dest.Config = maps.Clone(validDestination.Config)
				dest.Credentials = maps.Clone(validDestination.Credentials)
				dest.Config["tls"] = tc.tlsValue
				err := rabbitmqDestination.Validate(context.Background(), &dest)
				if tc.shouldError {
					var validationErr *destregistry.ErrDestinationValidation
					if !assert.ErrorAs(t, err, &validationErr) {
						return
					}
					assert.Equal(t, "config.tls", validationErr.Errors[0].Field)
					assert.Equal(t, "invalid", validationErr.Errors[0].Type)
				} else {
					assert.NoError(t, err)
				}
			})
		}
	})

	t.Run("should allow tls to be omitted", func(t *testing.T) {
		t.Parallel()
		dest := validDestination
		dest.Config = maps.Clone(validDestination.Config)
		dest.Credentials = maps.Clone(validDestination.Credentials)
		delete(dest.Config, "tls")
		assert.NoError(t, rabbitmqDestination.Validate(context.Background(), &dest))
	})
}

func TestRabbitMQDestination_ComputeTarget(t *testing.T) {
	t.Parallel()

	rabbitmqDestination, err := destrabbitmq.New(testutil.Registry.MetadataLoader(), nil)
	require.NoError(t, err)

	t.Run("should return 'exchange -> *' as target for destination with all topics", func(t *testing.T) {
		t.Parallel()
		destination := testutil.DestinationFactory.Any(
			testutil.DestinationFactory.WithType("rabbitmq"),
			testutil.DestinationFactory.WithConfig(map[string]string{
				"server_url": "localhost:5672",
				"exchange":   "my-exchange",
			}),
		)
		target := rabbitmqDestination.ComputeTarget(&destination)
		assert.Equal(t, "my-exchange -> *", target.Target)
	})

	t.Run("should return 'exchange -> topic1, topic2, topic3' as target", func(t *testing.T) {
		t.Parallel()
		destination := testutil.DestinationFactory.Any(
			testutil.DestinationFactory.WithType("rabbitmq"),
			testutil.DestinationFactory.WithConfig(map[string]string{
				"server_url": "localhost:5672",
				"exchange":   "my-exchange",
			}),
		)
		topics := []string{"topic1", "topic2", "topic3"}
		destination.Topics = topics
		target := rabbitmqDestination.ComputeTarget(&destination)
		assert.Equal(t, "my-exchange -> "+strings.Join(topics, ", "), target.Target)
	})

}

func TestRabbitMQDestination_PreprocessRejectsInvalidServerURL(t *testing.T) {
	t.Parallel()
	provider, err := destrabbitmq.New(testutil.Registry.MetadataLoader(), nil)
	require.NoError(t, err)

	for _, serverURL := range []string{"localhost:abc", "local%zzhost:5672"} {
		t.Run(serverURL, func(t *testing.T) {
			t.Parallel()
			dest := testutil.DestinationFactory.Any(
				testutil.DestinationFactory.WithType("rabbitmq"),
				testutil.DestinationFactory.WithConfig(map[string]string{
					"server_url": serverURL,
					"exchange":   "test-exchange",
				}),
				testutil.DestinationFactory.WithCredentials(map[string]string{
					"username": "guest",
					"password": "p@ss-secret",
				}),
			)
			err := provider.Preprocess(&dest, nil, &destregistry.PreprocessDestinationOpts{})
			var validationErr *destregistry.ErrDestinationValidation
			require.ErrorAs(t, err, &validationErr)
			assert.Equal(t, "config.server_url", validationErr.Errors[0].Field)
			assert.Equal(t, "invalid", validationErr.Errors[0].Type)
			assert.NotContains(t, err.Error(), "secret")
		})
	}

	t.Run("accepts reserved characters in credentials and a vhost", func(t *testing.T) {
		t.Parallel()
		dest := testutil.DestinationFactory.Any(
			testutil.DestinationFactory.WithType("rabbitmq"),
			testutil.DestinationFactory.WithConfig(map[string]string{
				"server_url": "localhost:5672/my-vhost",
				"exchange":   "test-exchange",
			}),
			testutil.DestinationFactory.WithCredentials(map[string]string{
				"username": "us@er",
				"password": "p%zz/a#ss:w?rd",
			}),
		)
		assert.NoError(t, provider.Preprocess(&dest, nil, &destregistry.PreprocessDestinationOpts{}))
	})
}
