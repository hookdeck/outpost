package destawskinesis

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awscreds "github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/kinesis"
	"github.com/hookdeck/outpost/internal/destregistry"
	"github.com/hookdeck/outpost/internal/destregistry/metadata"
	"github.com/hookdeck/outpost/internal/destregistry/partitionkey"
	"github.com/hookdeck/outpost/internal/models"
)

// Configuration types
type AWKKinesisConfig struct {
	StreamName           string
	Region               string
	Endpoint             string
	PartitionKeyTemplate string
}

type AWSKinesisCredentials struct {
	Key     string
	Secret  string
	Session string // optional
}

// Provider implementation
type AWSKinesisProvider struct {
	*destregistry.BaseProvider
	metadataInPayload    bool
	allowCustomEndpoints bool
}

var _ destregistry.Provider = (*AWSKinesisProvider)(nil) // Ensure interface compliance

// Option is a functional option for configuring AWSKinesisProvider
type Option func(*AWSKinesisProvider)

// WithMetadataInPayload sets whether metadata should be included in the payload
func WithMetadataInPayload(include bool) Option {
	return func(p *AWSKinesisProvider) {
		p.metadataInPayload = include
	}
}

func WithAllowCustomEndpoints(allow bool) Option {
	return func(p *AWSKinesisProvider) {
		p.allowCustomEndpoints = allow
	}
}

// Constructor
func New(loader metadata.MetadataLoader, basePublisherOpts []destregistry.BasePublisherOption, opts ...Option) (*AWSKinesisProvider, error) {
	base, err := destregistry.NewBaseProvider(loader, "aws_kinesis", basePublisherOpts...)
	if err != nil {
		return nil, err
	}
	provider := &AWSKinesisProvider{
		BaseProvider:      base,
		metadataInPayload: true,
	}

	for _, opt := range opts {
		opt(provider)
	}

	if !provider.allowCustomEndpoints {
		provider.OmitConfigField(destregistry.ConfigKeyEndpoint)
	}

	return provider, nil
}

// Validate performs destination-specific validation
func (p *AWSKinesisProvider) Validate(ctx context.Context, destination *models.Destination) error {
	if _, _, err := p.resolveConfig(ctx, destination); err != nil {
		return err
	}
	return partitionkey.Validate(destination.Config["partition_key_template"])
}

// CreatePublisher creates a new publisher instance
func (p *AWSKinesisProvider) CreatePublisher(ctx context.Context, destination *models.Destination) (destregistry.Publisher, error) {
	config, credentials, err := p.resolveConfig(ctx, destination)
	if err != nil {
		return nil, err
	}

	partitionKeyTemplate, err := newPartitionKeyTemplate(config.PartitionKeyTemplate, p.metadataInPayload)
	if err != nil {
		return nil, err
	}

	// Configure AWS SDK
	sdkConfig, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithCredentialsProvider(awscreds.NewStaticCredentialsProvider(
			credentials.Key,
			credentials.Secret,
			credentials.Session,
		)),
		awsconfig.WithRegion(config.Region),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}

	// Create Kinesis client with custom endpoint if provided
	kinesisClient := kinesis.NewFromConfig(sdkConfig, func(o *kinesis.Options) {
		if config.Endpoint != "" {
			o.BaseEndpoint = awssdk.String(config.Endpoint)
		}
	})

	return &AWSKinesisPublisher{
		BasePublisher:        p.BaseProvider.NewPublisher(destregistry.WithDeliveryMetadata(destination.DeliveryMetadata)),
		client:               kinesisClient,
		streamName:           config.StreamName,
		partitionKeyTemplate: partitionKeyTemplate,
		metadataInPayload:    p.metadataInPayload,
	}, nil
}

// resolveConfig parses the destination config and credentials
func (p *AWSKinesisProvider) resolveConfig(ctx context.Context, destination *models.Destination) (*AWKKinesisConfig, *AWSKinesisCredentials, error) {
	// Validate basic requirements using the base provider
	if err := p.BaseProvider.Validate(ctx, destination); err != nil {
		return nil, nil, err
	}

	if err := destregistry.ValidateCustomEndpointAllowed(p.allowCustomEndpoints, destination); err != nil {
		return nil, nil, err
	}

	// Validate endpoint if provided
	if endpoint := destination.Config["endpoint"]; endpoint != "" {
		parsedURL, err := url.Parse(endpoint)
		if err != nil || !parsedURL.IsAbs() || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
			return nil, nil, destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{
				{
					Field: "config.endpoint",
					Type:  "pattern",
				},
			})
		}
	}

	return &AWKKinesisConfig{
			StreamName:           destination.Config["stream_name"],
			Region:               destination.Config["region"],
			Endpoint:             destination.Config["endpoint"],
			PartitionKeyTemplate: destination.Config["partition_key_template"],
		}, &AWSKinesisCredentials{
			Key:     destination.Credentials["key"],
			Secret:  destination.Credentials["secret"],
			Session: destination.Credentials["session"],
		}, nil
}

// ComputeTarget returns a human-readable target for display
func (p *AWSKinesisProvider) ComputeTarget(destination *models.Destination) destregistry.DestinationTarget {
	streamName := destination.Config["stream_name"]
	region := destination.Config["region"]
	return destregistry.DestinationTarget{
		Target:    fmt.Sprintf("%s in %s", streamName, region),
		TargetURL: "",
	}
}

// Preprocess sets defaults and standardizes values
func (p *AWSKinesisProvider) Preprocess(newDestination *models.Destination, originalDestination *models.Destination, opts *destregistry.PreprocessDestinationOpts) error {
	if newDestination.Config == nil {
		return nil
	}

	// Validate the config after preprocessing
	if _, _, err := p.resolveConfig(context.Background(), newDestination); err != nil {
		return err
	}

	return nil
}

// newPartitionKeyTemplate compiles the template against what the record holds:
// metadata and data side by side, or the data alone.
func newPartitionKeyTemplate(template string, metadataInPayload bool) (*partitionkey.Template, error) {
	if metadataInPayload {
		return partitionkey.New(template)
	}
	return partitionkey.NewDataOnly(template)
}

// Publisher implementation
type AWSKinesisPublisher struct {
	*destregistry.BasePublisher
	client               *kinesis.Client
	streamName           string
	partitionKeyTemplate *partitionkey.Template
	metadataInPayload    bool
}

// Close handles resource cleanup
func (p *AWSKinesisPublisher) Close() error {
	p.BasePublisher.StartClose()
	// No specific resources to clean up as the AWS SDK handles its own cleanup
	return nil
}

// Format prepares the event for sending to Kinesis
func (p *AWSKinesisPublisher) Format(ctx context.Context, event *models.Event) (*kinesis.PutRecordInput, error) {
	var payload map[string]interface{}
	var data []byte
	var err error

	if p.metadataInPayload {
		// Prepare metadata
		metadata := p.BasePublisher.MakeMetadata(event, time.Now())
		metadataMap := make(map[string]interface{})
		for k, v := range metadata {
			metadataMap[k] = v
		}

		// Use json.RawMessage to preserve original key order in data
		envelope := map[string]interface{}{
			"metadata": metadataMap,
			"data":     json.RawMessage(event.Data),
		}

		data, err = json.Marshal(envelope)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal payload: %w", err)
		}

		payload = map[string]interface{}{"metadata": metadataMap}
	} else {
		// Use raw bytes directly to preserve key order
		data = []byte(event.Data)
	}

	// Parse the data for partition key JMESPath evaluation only when the
	// template reads it, and only the values it reads.
	// Guarded by TestFormat_NoTemplateDoesNotParseData,
	// TestFormat_MetadataTemplateDoesNotParseData and
	// TestFormat_DataTemplateDoesNotParseWholeData.
	if p.partitionKeyTemplate.ReadsData() {
		dataMap, err := p.partitionKeyTemplate.ParseData(event.Data)
		if err != nil {
			return nil, fmt.Errorf("failed to parse event data: %w", err)
		}
		if p.metadataInPayload {
			payload["data"] = dataMap
		} else {
			payload = dataMap
		}
	}

	// Get partition key from template or use event ID as default
	partitionKey, err := p.partitionKeyTemplate.Evaluate(payload, event.ID)
	if err != nil {
		// If template evaluation fails, log the error and fall back to event ID
		partitionKey = event.ID
	}

	// Create the PutRecord input
	return &kinesis.PutRecordInput{
		StreamName:   awssdk.String(p.streamName),
		Data:         data,
		PartitionKey: awssdk.String(partitionKey),
	}, nil
}

// Publish sends an event to the Kinesis stream
func (p *AWSKinesisPublisher) Publish(ctx context.Context, event *models.Event) (*destregistry.Delivery, error) {
	if err := p.BasePublisher.StartPublish(); err != nil {
		return nil, err
	}
	defer p.BasePublisher.FinishPublish()

	// Format the event into a PutRecordInput
	input, err := p.Format(ctx, event)
	if err != nil {
		return destregistry.NewFormatError("aws_kinesis", "", err)
	}

	// Send the record to Kinesis
	result, err := p.client.PutRecord(ctx, input)
	if err != nil {
		return &destregistry.Delivery{
				Status: "failed",
				Code:   "ERR",
				Response: map[string]interface{}{
					"error": err.Error(),
				},
			}, destregistry.NewErrDestinationPublishAttempt(
				err,
				"aws_kinesis",
				map[string]interface{}{
					"error":         formatAWSError(err),
					"stream_name":   p.streamName,
					"partition_key": *input.PartitionKey,
				},
			)
	}

	// Return success with partition key info
	return &destregistry.Delivery{
		Status: "success",
		Code:   "OK",
		Response: map[string]interface{}{
			"shard_id":        awssdk.ToString(result.ShardId),
			"sequence_number": awssdk.ToString(result.SequenceNumber),
			"partition_key":   *input.PartitionKey,
		},
	}, nil
}

// Helper function to format AWS errors
func formatAWSError(err error) string {
	if strings.Contains(err.Error(), "ResourceNotFoundException") {
		return "stream_not_found"
	} else if strings.Contains(err.Error(), "AccessDeniedException") {
		return "access_denied"
	} else if strings.Contains(err.Error(), "ProvisionedThroughputExceededException") {
		return "throughput_exceeded"
	} else if strings.Contains(err.Error(), "ValidationException") {
		return "validation_error"
	}
	return "request_failed"
}

// NewAWSKinesisPublisher creates a new publisher for testing purposes
func NewAWSKinesisPublisher(client *kinesis.Client, streamName, partitionKeyTemplate string, metadataInPayload bool) *AWSKinesisPublisher {
	template, err := newPartitionKeyTemplate(partitionKeyTemplate, metadataInPayload)
	if err != nil {
		panic(fmt.Sprintf("invalid partition key template: %v", err))
	}
	return &AWSKinesisPublisher{
		BasePublisher:        &destregistry.BasePublisher{},
		client:               client,
		streamName:           streamName,
		partitionKeyTemplate: template,
		metadataInPayload:    metadataInPayload,
	}
}
