package destregistrydefault

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/hookdeck/outpost/internal/destregistry"
	"github.com/hookdeck/outpost/internal/destregistry/providers/destawseventbridge"
	"github.com/hookdeck/outpost/internal/destregistry/providers/destawskinesis"
	"github.com/hookdeck/outpost/internal/destregistry/providers/destawss3"
	"github.com/hookdeck/outpost/internal/destregistry/providers/destawssqs"
	"github.com/hookdeck/outpost/internal/destregistry/providers/destazureservicebus"
	"github.com/hookdeck/outpost/internal/destregistry/providers/destcfqueues"
	"github.com/hookdeck/outpost/internal/destregistry/providers/destgcppubsub"
	"github.com/hookdeck/outpost/internal/destregistry/providers/desthookdeck"
	"github.com/hookdeck/outpost/internal/destregistry/providers/destkafka"
	"github.com/hookdeck/outpost/internal/destregistry/providers/destmcp"
	"github.com/hookdeck/outpost/internal/destregistry/providers/destrabbitmq"
	"github.com/hookdeck/outpost/internal/destregistry/providers/destwebhook"
	"github.com/hookdeck/outpost/internal/emetrics"
	"github.com/hookdeck/outpost/internal/netguard"
	"github.com/hookdeck/outpost/internal/proxychain"
)

// WebhookHeaderConfig is the resolved directive for a single webhook system
// header. The config layer collapses the three-state name config (and the
// deprecated DISABLE_* flag) into this: an empty Name with Disabled false means
// "use the default '<prefix>' + key".
type WebhookHeaderConfig struct {
	Name     string
	Disabled bool
}

type DestWebhookConfig struct {
	// MetadataName selects the metadata/providers entry describing the
	// provider; empty means "webhook".
	MetadataName             string
	ProxyURL                 string
	HeaderPrefix             string
	EventIDHeader            WebhookHeaderConfig
	SignatureHeader          WebhookHeaderConfig
	TimestampHeader          WebhookHeaderConfig
	TopicHeader              WebhookHeaderConfig
	TimestampFormat          string
	SignatureContentTemplate string
	SignatureHeaderTemplate  string
	SignatureEncoding        string
	SignatureAlgorithm       string
	SigningSecretTemplate    string
	MaxResponseBodyBytes     int
	FollowRedirects          bool
	SignatureSecretEncoding  string
	SignatureSecretPrefix    string
	Compat                   *destwebhook.CompatSignatureConfig
}

type DestAWSKinesisConfig struct {
	MetadataInPayload bool
}

type DestAWSEventBridgeConfig struct {
	Source string
}

type RegisterDefaultDestinationOptions struct {
	UserAgent                   string
	IncludeMillisecondTimestamp bool
	// ProxyURL is the forward proxy chain for RabbitMQ and Kafka. Webhooks
	// use Webhook.ProxyURL only; the config layer resolves its fallback to
	// this value.
	ProxyURL       string
	Webhook        *DestWebhookConfig
	AWSKinesis     *DestAWSKinesisConfig
	AWSEventBridge *DestAWSEventBridgeConfig
	MCP            *destmcp.Config

	BlockPrivateAddresses   bool
	PrivateAddressAllowlist []string

	AllowCustomEndpoints bool

	// DeliveryMaxConcurrency is the delivery worker pool size. It bounds how
	// many deliveries can be in flight, and therefore how many connections a
	// single destination could need. 0 leaves Go's per-host default in place.
	DeliveryMaxConcurrency int
}

// WebhookEnvProxyIgnored reports whether HTTP_PROXY/HTTPS_PROXY are set but
// ignored for webhooks: the address guard is on and no webhook proxy is set.
func WebhookEnvProxyIgnored(opts RegisterDefaultDestinationOptions) bool {
	if !opts.BlockPrivateAddresses || opts.Webhook == nil || strings.TrimSpace(opts.Webhook.ProxyURL) != "" {
		return false
	}
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"} {
		if os.Getenv(k) != "" {
			return true
		}
	}
	return false
}

// RegisterDefault registers the default destination providers with the registry.
// NOTE: The order of registration will determine the order of the provider array
// returned when listing providers.
func RegisterDefault(registry destregistry.Registry, opts RegisterDefaultDestinationOptions) error {
	loader := registry.MetadataLoader()

	// Build base publisher options that apply to all providers
	basePublisherOpts := []destregistry.BasePublisherOption{}
	if opts.IncludeMillisecondTimestamp {
		basePublisherOpts = append(basePublisherOpts, destregistry.WithMillisecondTimestamp(opts.IncludeMillisecondTimestamp))
	}

	// Webhook destinations fan out across arbitrarily many hosts, so their pool
	// needs breadth as well as depth. The hookdeck provider talks to one host.
	fanOutPool := destregistry.SizeFanOutPool(opts.DeliveryMaxConcurrency)
	singleHostPool := destregistry.SizeSingleHostPool(opts.DeliveryMaxConcurrency)

	emeter, err := emetrics.New()
	if err != nil {
		return err
	}
	connObserver := func(destinationType string) func(bool) {
		return func(reused bool) {
			emeter.DeliveryConnection(context.Background(), reused, destinationType)
		}
	}

	proxy, err := proxychain.Parse(opts.ProxyURL)
	if err != nil {
		return fmt.Errorf("destinations proxy: %w", err)
	}

	var webhookProxy []*url.URL
	if opts.Webhook != nil {
		webhookProxy, err = proxychain.Parse(opts.Webhook.ProxyURL)
		if err != nil {
			return fmt.Errorf("webhook proxy: %w", err)
		}
	}

	webhookOpts := []destwebhook.Option{
		destwebhook.WithUserAgent(opts.UserAgent),
		destwebhook.WithConnectionPool(fanOutPool),
		destwebhook.WithConnectionObserver(connObserver("webhook")),
	}
	if opts.Webhook != nil {
		webhookOpts = append(webhookOpts,
			destwebhook.WithProxy(webhookProxy),
			destwebhook.WithHeaderPrefix(opts.Webhook.HeaderPrefix),
			destwebhook.WithEventIDHeader(opts.Webhook.EventIDHeader.Name, opts.Webhook.EventIDHeader.Disabled),
			destwebhook.WithSignatureHeader(opts.Webhook.SignatureHeader.Name, opts.Webhook.SignatureHeader.Disabled),
			destwebhook.WithTimestampHeader(opts.Webhook.TimestampHeader.Name, opts.Webhook.TimestampHeader.Disabled),
			destwebhook.WithTopicHeader(opts.Webhook.TopicHeader.Name, opts.Webhook.TopicHeader.Disabled),
			destwebhook.WithTimestampFormat(opts.Webhook.TimestampFormat),
			destwebhook.WithSignatureContentTemplate(opts.Webhook.SignatureContentTemplate),
			destwebhook.WithSignatureHeaderTemplate(opts.Webhook.SignatureHeaderTemplate),
			destwebhook.WithSignatureEncoding(opts.Webhook.SignatureEncoding),
			destwebhook.WithSignatureAlgorithm(opts.Webhook.SignatureAlgorithm),
			destwebhook.WithSigningSecretTemplate(opts.Webhook.SigningSecretTemplate),
			destwebhook.WithMaxResponseBodyBytes(opts.Webhook.MaxResponseBodyBytes),
			destwebhook.WithFollowRedirects(opts.Webhook.FollowRedirects),
			destwebhook.WithSecretEncoding(opts.Webhook.SignatureSecretEncoding, opts.Webhook.SignatureSecretPrefix),
			destwebhook.WithCompatSignature(opts.Webhook.Compat),
		)
		if opts.BlockPrivateAddresses {
			allowlist, err := netguard.ParseAllowlist(opts.PrivateAddressAllowlist)
			if err != nil {
				return fmt.Errorf("private address allowlist: %w", err)
			}
			webhookOpts = append(webhookOpts, destwebhook.WithAddressGuard(&netguard.Guard{Allowlist: allowlist}))
		}
		if opts.Webhook.MetadataName != "" {
			webhookOpts = append(webhookOpts, destwebhook.WithMetadataName(opts.Webhook.MetadataName))
		}
	}
	webhook, err := destwebhook.New(loader, basePublisherOpts, webhookOpts...)
	if err != nil {
		return err
	}
	registry.RegisterProvider("webhook", webhook)

	hookdeck, err := desthookdeck.New(loader, basePublisherOpts,
		desthookdeck.WithUserAgent(opts.UserAgent),
		desthookdeck.WithConnectionPool(singleHostPool),
		desthookdeck.WithConnectionObserver(connObserver("hookdeck")))
	if err != nil {
		return err
	}
	registry.RegisterProvider("hookdeck", hookdeck)

	awsSQS, err := destawssqs.New(loader, basePublisherOpts, destawssqs.WithAllowCustomEndpoints(opts.AllowCustomEndpoints))
	if err != nil {
		return err
	}
	registry.RegisterProvider("aws_sqs", awsSQS)

	awsEventBridgeOpts := []destawseventbridge.Option{destawseventbridge.WithAllowCustomEndpoints(opts.AllowCustomEndpoints)}
	if opts.AWSEventBridge != nil {
		awsEventBridgeOpts = append(awsEventBridgeOpts,
			destawseventbridge.WithSource(opts.AWSEventBridge.Source),
		)
	}
	awsEventBridge, err := destawseventbridge.New(loader, basePublisherOpts, awsEventBridgeOpts...)
	if err != nil {
		return err
	}
	registry.RegisterProvider("aws_eventbridge", awsEventBridge)

	awsKinesisOpts := []destawskinesis.Option{destawskinesis.WithAllowCustomEndpoints(opts.AllowCustomEndpoints)}
	if opts.AWSKinesis != nil {
		awsKinesisOpts = append(awsKinesisOpts,
			destawskinesis.WithMetadataInPayload(opts.AWSKinesis.MetadataInPayload),
		)
	}
	awsKinesis, err := destawskinesis.New(loader, basePublisherOpts, awsKinesisOpts...)
	if err != nil {
		return err
	}
	registry.RegisterProvider("aws_kinesis", awsKinesis)

	awsS3, err := destawss3.New(loader, basePublisherOpts, destawss3.WithAllowCustomEndpoints(opts.AllowCustomEndpoints))
	if err != nil {
		return err
	}
	registry.RegisterProvider("aws_s3", awsS3)

	gcpPubSub, err := destgcppubsub.New(loader, basePublisherOpts, destgcppubsub.WithAllowCustomEndpoints(opts.AllowCustomEndpoints))
	if err != nil {
		return err
	}
	registry.RegisterProvider("gcp_pubsub", gcpPubSub)

	azureServiceBus, err := destazureservicebus.New(loader, basePublisherOpts)
	if err != nil {
		return err
	}
	registry.RegisterProvider("azure_servicebus", azureServiceBus)

	var brokerGuard *netguard.Guard
	if opts.BlockPrivateAddresses {
		allowlist, err := netguard.ParseAllowlist(opts.PrivateAddressAllowlist)
		if err != nil {
			return fmt.Errorf("private address allowlist: %w", err)
		}
		brokerGuard = &netguard.Guard{Allowlist: allowlist}
	}
	rabbitmq, err := destrabbitmq.New(loader, basePublisherOpts, destrabbitmq.WithProxy(proxy), destrabbitmq.WithAddressGuard(brokerGuard))
	if err != nil {
		return err
	}
	registry.RegisterProvider("rabbitmq", rabbitmq)

	kafkaDest, err := destkafka.New(loader, basePublisherOpts, destkafka.WithProxy(proxy), destkafka.WithAddressGuard(brokerGuard))
	if err != nil {
		return err
	}
	registry.RegisterProvider("kafka", kafkaDest)

	cloudflareQueues, err := destcfqueues.New(loader, basePublisherOpts,
		destcfqueues.WithUserAgent(opts.UserAgent),
		destcfqueues.WithConnectionPool(singleHostPool),
		destcfqueues.WithConnectionObserver(connObserver("cloudflare_queues")))
	if err != nil {
		return err
	}
	registry.RegisterProvider("cloudflare_queues", cloudflareQueues)

	if opts.MCP != nil {
		mcp, err := destmcp.New(loader, *opts.MCP)
		if err != nil {
			return err
		}
		registry.RegisterProvider(destmcp.Type, mcp)
	}

	return nil
}
