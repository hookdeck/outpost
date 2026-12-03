package apirouter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"github.com/hookdeck/outpost/internal/idempotence"
	"github.com/hookdeck/outpost/internal/idgen"
	"github.com/hookdeck/outpost/internal/logging"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/hookdeck/outpost/internal/publishmq"
)

type eventHandler interface {
	Handle(ctx context.Context, event *models.Event) (*publishmq.HandleResult, error)
}

type PublishHandlers struct {
	logger       *logging.Logger
	eventHandler eventHandler
}

func NewPublishHandlers(
	logger *logging.Logger,
	eventHandler eventHandler,
) *PublishHandlers {
	return &PublishHandlers{
		logger:       logger,
		eventHandler: eventHandler,
	}
}

func (h *PublishHandlers) Ingest(c *gin.Context) {
	var publishedEvent PublishedEvent
	if err := bindPublishedEvent(c.Request, &publishedEvent); err != nil {
		AbortWithValidationError(c, err)
		return
	}
	// json.RawMessage is []byte, so binding:"required" only checks non-nil.
	// We must reject null, invalid JSON, and non-object types (strings,
	// numbers, arrays) since the system expects data to be a JSON object.
	if !json.Valid(publishedEvent.Data) || publishedEvent.Data[0] != '{' {
		AbortWithValidationError(c, ErrorResponse{
			Code:    http.StatusUnprocessableEntity,
			Message: "validation error",
			Data:    []string{"data must be a valid JSON object"},
		})
		return
	}
	event := publishedEvent.toEvent()
	result, err := h.eventHandler.Handle(c.Request.Context(), &event)
	if err != nil {
		if errors.Is(err, idempotence.ErrConflict) {
			AbortWithError(c, http.StatusConflict, ErrorResponse{
				Code:    http.StatusConflict,
				Message: "event conflict, retry later",
			})
		} else if errors.Is(err, publishmq.ErrRequiredTopic) {
			AbortWithValidationError(c, ErrorResponse{
				Code:    http.StatusUnprocessableEntity,
				Message: "validation error",
				Err:     err,
				Data:    []string{"topic is required"},
			})
		} else if errors.Is(err, publishmq.ErrInvalidTopic) {
			AbortWithValidationError(c, ErrorResponse{
				Code:    http.StatusUnprocessableEntity,
				Message: "validation error",
				Err:     err,
				Data:    []string{"topic is invalid"},
			})
		} else {
			AbortWithError(c, http.StatusInternalServerError, NewErrInternalServer(err))
		}
		return
	}
	c.JSON(http.StatusAccepted, result)
}

// maxBodyPresizeBytes matches the default event size limit. A request body is
// buffered up front only to this size; the rest of a larger one is buffered as
// it arrives, so a declared Content-Length that is never delivered costs
// nothing.
const maxBodyPresizeBytes = 1 << 20

// bindPublishedEvent reads the body into one buffer and decodes it, so the
// event data is a sub-slice of that buffer instead of a copy, and validates
// the result like gin's JSON binding. Reading stops at the limit that
// RequestBodyLimitMiddleware sets on the body, so a chunked body whose JSON
// value is complete but is followed by bytes past the limit is rejected.
func bindPublishedEvent(req *http.Request, event *PublishedEvent) error {
	if req.Body == nil {
		return errors.New("invalid request")
	}
	var buf bytes.Buffer
	// ReadFrom grows when less than MinRead is free, which would double a
	// buffer that fits the body exactly.
	buf.Grow(int(min(max(req.ContentLength, 0), maxBodyPresizeBytes)) + bytes.MinRead)
	if _, err := buf.ReadFrom(req.Body); err != nil {
		return err
	}
	body := buf.Bytes()
	decoder := &publishedEventDecoder{event, dataRef{&event.Data}}
	err := json.Unmarshal(body, decoder)
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) && syntaxErr.Offset > 0 && json.Valid(body[:syntaxErr.Offset-1]) {
		// A complete value precedes the error byte, so the error is trailing
		// data. json.Decoder stops after the first value; Unmarshal rejects
		// what follows.
		err = json.Unmarshal(body[:syntaxErr.Offset-1], decoder)
	}
	if err != nil {
		return err
	}
	return binding.Validator.ValidateStruct(event)
}

// dataRef decodes a JSON value into *Data by keeping the sub-slice of the input
// that json.Unmarshal passes, instead of copying it like json.RawMessage does.
// The capacity is capped so an append can't write into the rest of the body.
type dataRef struct{ dst *json.RawMessage }

func (r dataRef) UnmarshalJSON(b []byte) error {
	*r.dst = b[:len(b):len(b)]
	return nil
}

// publishedEventDecoder decodes a PublishedEvent with Data kept as a sub-slice
// of the input: its shallower Data field shadows PublishedEvent.Data.
type publishedEventDecoder struct {
	*PublishedEvent
	Data dataRef `json:"data"`
}

type PublishedEvent struct {
	ID               string            `json:"id"`
	TenantID         string            `json:"tenant_id" binding:"required"`
	DestinationID    string            `json:"destination_id"`
	Topic            string            `json:"topic"`
	EligibleForRetry *bool             `json:"eligible_for_retry"`
	Time             time.Time         `json:"time"`
	Metadata         map[string]string `json:"metadata"`
	Data             json.RawMessage   `json:"data" binding:"required"`
}

func (p *PublishedEvent) toEvent() models.Event {
	id := p.ID
	if id == "" {
		id = idgen.Event()
	}
	eventTime := p.Time
	if eventTime.IsZero() {
		eventTime = time.Now()
	}
	eligibleForRetry := true
	if p.EligibleForRetry != nil {
		eligibleForRetry = *p.EligibleForRetry
	}
	metadata := p.Metadata
	if metadata == nil {
		// metadata is jsonb NOT NULL in the log store; a missing metadata
		// field must become an empty map, never a nil one.
		metadata = map[string]string{}
	}
	return models.Event{
		ID:               id,
		TenantID:         p.TenantID,
		DestinationID:    p.DestinationID,
		Topic:            p.Topic,
		EligibleForRetry: eligibleForRetry,
		Time:             eventTime,
		Metadata:         metadata,
		Data:             p.Data,
	}
}
