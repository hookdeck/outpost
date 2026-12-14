package models

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hookdeck/outpost/internal/simplejsonmatch"
)

var (
	ErrInvalidTopics       = errors.New("validation failed: invalid topics")
	ErrInvalidTopicsFormat = errors.New("validation failed: invalid topics format")
	ErrFilterTooDeep       = fmt.Errorf("validation failed: filter is nested more than %d levels deep", MaxFilterDepth)
)

type Tenant struct {
	ID                string    `json:"id" redis:"id"`
	DestinationsCount int       `json:"destinations_count" redis:"-"`
	Topics            []string  `json:"topics" redis:"-"`
	Metadata          Metadata  `json:"metadata,omitempty" redis:"-"`
	CreatedAt         time.Time `json:"created_at" redis:"created_at"`
	UpdatedAt         time.Time `json:"updated_at" redis:"updated_at"`
}

// DestinationTypeMCP is the experimental MCP Events destination type.
const DestinationTypeMCP = "mcp"

// InternalDestinationTypes lists the destination types that Outpost manages
// itself, not tenants.
func InternalDestinationTypes() []string {
	return []string{DestinationTypeMCP}
}

// IsInternalDestinationType reports whether destinations of the type are
// managed by Outpost itself, not by tenants.
func IsInternalDestinationType(destinationType string) bool {
	return slices.Contains(InternalDestinationTypes(), destinationType)
}

type Destination struct {
	ID               string           `json:"id" redis:"id"`
	TenantID         string           `json:"tenant_id" redis:"-"`
	Type             string           `json:"type" redis:"type"`
	Topics           Topics           `json:"topics" redis:"-"`
	Filter           Filter           `json:"filter,omitempty" redis:"-"`
	Config           Config           `json:"config" redis:"-"`
	Credentials      Credentials      `json:"credentials" redis:"-"`
	DeliveryMetadata DeliveryMetadata `json:"delivery_metadata,omitempty" redis:"-"`
	Metadata         Metadata         `json:"metadata,omitempty" redis:"-"`
	CreatedAt        time.Time        `json:"created_at" redis:"created_at"`
	UpdatedAt        time.Time        `json:"updated_at" redis:"updated_at"`
	DisabledAt       *time.Time       `json:"disabled_at" redis:"disabled_at"`

	// Version is the store's write counter at the time of the read. It is not
	// part of the API; UpdateDestination uses it to detect concurrent writes.
	Version int64 `json:"-" redis:"-"`

	// ExpiresAt is not exposed in the API. Once past, the destination receives no events.
	ExpiresAt *time.Time `json:"-" redis:"expires_at"`
}

// DestinationInfo is the part of a Destination that travels on the log queue and
// in operator event payloads. It leaves out credentials and delivery metadata.
type DestinationInfo struct {
	ID         string     `json:"id"`
	TenantID   string     `json:"tenant_id"`
	Type       string     `json:"type"`
	Topics     Topics     `json:"topics"`
	Config     Config     `json:"config"`
	CreatedAt  time.Time  `json:"created_at"`
	DisabledAt *time.Time `json:"disabled_at"`
}

// Info returns the destination without credentials or delivery metadata.
func (d *Destination) Info() *DestinationInfo {
	return &DestinationInfo{
		ID:         d.ID,
		TenantID:   d.TenantID,
		Type:       d.Type,
		Topics:     d.Topics,
		Config:     d.Config,
		CreatedAt:  d.CreatedAt,
		DisabledAt: d.DisabledAt,
	}
}

func (d *Destination) IsExpired(now time.Time) bool {
	return d.ExpiresAt != nil && !now.Before(*d.ExpiresAt)
}

func (d *Destination) Validate(topics []string, allowWildcards bool) error {
	if err := d.Topics.Validate(topics, allowWildcards); err != nil {
		return err
	}
	return d.Filter.Validate()
}

// MatchEvent checks if the destination matches the given event.
// Returns true if the destination is enabled and not expired, topic matches,
// and filter matches.
// Embedded wildcard topic patterns are ignored when allowWildcards is false.
func (d *Destination) MatchEvent(event Event, allowWildcards bool) bool {
	if d.DisabledAt != nil || d.IsExpired(time.Now()) {
		return false
	}
	if !d.Topics.MatchTopic(event.Topic, allowWildcards) {
		return false
	}
	return MatchFilter(d.Filter, event)
}

// MatchFilter checks if the given event matches the filter.
// Returns true if no filter is set (nil or empty) or if the event matches the filter.
func MatchFilter(filter Filter, event Event) bool {
	return NewFilterInput(event).Match(filter)
}

// FilterInput parses the event data on the first Match with a filter and reuses
// it. Use one per event; not safe for concurrent use.
type FilterInput struct {
	event Event
	input map[string]any
}

func NewFilterInput(event Event) *FilterInput {
	return &FilterInput{event: event}
}

func (f *FilterInput) Match(filter Filter) bool {
	if len(filter) == 0 {
		return true
	}
	// Possible further saving: filters on id, topic or metadata alone don't
	// need data, so the parse could be skipped when no filter references data.
	// That needs a walk of each filter (including $or/$and) for a data key.
	if f.input == nil {
		f.input = buildFilterInput(f.event)
	}
	return simplejsonmatch.Match(f.input, map[string]any(filter))
}

func buildFilterInput(event Event) map[string]any {
	filterInput := map[string]any{
		"id":       event.ID,
		"topic":    event.Topic,
		"time":     event.Time.Format("2006-01-02T15:04:05Z07:00"),
		"metadata": map[string]any{},
		"data":     map[string]any{},
	}
	// Convert metadata to map[string]any
	if event.Metadata != nil {
		metadata := make(map[string]any)
		for k, v := range event.Metadata {
			metadata[k] = v
		}
		filterInput["metadata"] = metadata
	}
	// Parse data from raw JSON.
	// ParsedData() should never fail here: ingestion validates that Data is a
	// valid JSON object. If it does fail, we fall back to empty data so the
	// filter runs against no data fields (likely a no-match).
	parsed, err := event.ParsedData()
	if err == nil && parsed != nil {
		filterInput["data"] = parsed
	}
	return filterInput
}

type Event struct {
	ID                    string    `json:"id"`
	TenantID              string    `json:"tenant_id"`
	DestinationID         string    `json:"destination_id"`
	MatchedDestinationIDs []string  `json:"matched_destination_ids"`
	Topic                 string    `json:"topic"`
	EligibleForRetry      bool      `json:"eligible_for_retry"`
	Time                  time.Time `json:"time"`
	// Nil when read from the log store without it (see logstore.ListAttemptRequest.Include).
	Metadata Metadata `json:"metadata"`
	// Empty when read from the log store without it (see logstore.ListAttemptRequest.Include).
	//
	// Read-only: it may share memory with the message it was decoded from.
	// Never modify it in place.
	Data Data `json:"data"`

	// Telemetry data, must exist to properly trace events between publish receiver & delivery handler
	Telemetry *EventTelemetry `json:"telemetry,omitempty"`
}

// ParsedData unmarshals the raw JSON Data into a map[string]any.
// This is used by code that needs to inspect individual fields (e.g. filters,
// partition-key extraction) without losing the original byte representation.
func (e *Event) ParsedData() (map[string]any, error) {
	if len(e.Data) == 0 {
		return nil, nil
	}
	var m map[string]any
	if err := json.Unmarshal(e.Data, &m); err != nil {
		return nil, err
	}
	return m, nil
}

const (
	AttemptStatusSuccess = "success"
	AttemptStatusFailed  = "failed"
)

type Attempt struct {
	ID              string    `json:"id"`
	TenantID        string    `json:"tenant_id"`
	EventID         string    `json:"event_id"`
	DestinationID   string    `json:"destination_id"`
	DestinationType string    `json:"destination_type"`
	AttemptNumber   int       `json:"attempt_number"`
	Manual          bool      `json:"manual"`
	Status          string    `json:"status"`
	Time            time.Time `json:"time"`
	Code            string    `json:"code"`
	// Nil when read from the log store without it (see logstore.ListAttemptRequest.Include).
	ResponseData map[string]interface{} `json:"response_data"`
	// Provider response time in ms, measured around Publish. Nil when the
	// attempt never reached the provider or predates latency tracking.
	LatencyMs *int64 `json:"latency_ms"`
}

// ============================== Types ==============================

type Topics []string

// isWildcardPattern reports whether topic embeds a wildcard, such as "user.*".
// The standalone "*" is not a pattern.
func isWildcardPattern(topic string) bool {
	return topic != "*" && strings.Contains(topic, "*")
}

func (t *Topics) MatchesAll() bool {
	return len(*t) == 1 && (*t)[0] == "*"
}

// MatchTopic reports whether an event topic matches this subscription.
// The standalone "*" keeps its subscribe-to-all meaning when allowWildcards is
// false, while embedded wildcard patterns such as "user.*" are ignored.
func (t *Topics) MatchTopic(eventTopic string, allowWildcards bool) bool {
	if eventTopic == "" || eventTopic == "*" || t.MatchesAll() {
		return true
	}
	for _, topic := range *t {
		if !allowWildcards && isWildcardPattern(topic) {
			continue
		}
		if matchTopicPattern(topic, eventTopic) {
			return true
		}
	}
	return false
}

// WithoutWildcardPatterns returns the topics with embedded wildcard patterns
// such as "user.*" removed. The standalone "*" is kept.
func (t Topics) WithoutWildcardPatterns() Topics {
	if t == nil {
		return nil
	}
	result := make(Topics, 0, len(t))
	for _, topic := range t {
		if !isWildcardPattern(topic) {
			result = append(result, topic)
		}
	}
	return result
}

func (t *Topics) Validate(availableTopics []string, allowWildcards bool) error {
	if len(*t) == 0 {
		return ErrInvalidTopics
	}
	if t.MatchesAll() {
		return nil
	}
	// If no available topics are configured, allow any exact topic.
	if len(availableTopics) == 0 {
		if !allowWildcards {
			for _, topic := range *t {
				if strings.Contains(topic, "*") {
					return ErrInvalidTopics
				}
			}
		}
		return nil
	}
	for _, topic := range *t {
		if topic == "*" {
			return ErrInvalidTopics
		}
		if isWildcardPattern(topic) {
			if !allowWildcards {
				return ErrInvalidTopics
			}
			if !topicPatternMatchesAny(topic, availableTopics) {
				return ErrInvalidTopics
			}
			continue
		}
		if !slices.Contains(availableTopics, topic) {
			return ErrInvalidTopics
		}
	}
	return nil
}

// Normalize returns a topic set with redundant entries removed, preserving
// first-seen order. It performs two reductions:
//
//   - exact duplicates are collapsed to their first occurrence
//     (["user.created","user.created"] -> ["user.created"]).
//   - an entry is folded away when a sibling wildcard pattern covers it and the
//     entry does not itself cover that sibling
//     (["user.*","user.created"] -> ["user.*"]).
//
// Two mutually-non-covering patterns are both kept
// (["*.created","user.*"] is unchanged), and ["*"] is returned as-is.
// Normalization never changes MatchTopic results: it only drops entries that
// are already covered by a retained entry.
func (t Topics) Normalize() Topics {
	if t.MatchesAll() || len(t) <= 1 {
		return t
	}
	result := make(Topics, 0, len(t))
	for _, e := range t {
		if slices.Contains(result, e) {
			continue // exact duplicate of an already-kept entry
		}
		if coveredByOther(e, t) {
			continue // folded into a strictly-more-general sibling pattern
		}
		result = append(result, e)
	}
	return result
}

// coveredByOther reports whether entry e is covered by some other entry p in
// topics such that p covers e but e does not cover p (p is strictly more
// general). This keeps mutually-covering entries and pattern pairs that neither
// covers, so only strictly-redundant entries are folded.
func coveredByOther(e string, topics Topics) bool {
	for _, p := range topics {
		if p == e {
			continue
		}
		if matchTopicPattern(p, e) && !matchTopicPattern(e, p) {
			return true
		}
	}
	return false
}

func topicPatternMatchesAny(pattern string, topics []string) bool {
	for _, topic := range topics {
		if matchTopicPattern(pattern, topic) {
			return true
		}
	}
	return false
}

func matchTopicPattern(pattern, topic string) bool {
	if pattern == topic {
		return true
	}
	if !strings.Contains(pattern, "*") {
		return false
	}

	patternIndex, topicIndex := 0, 0
	starIndex, starTopicIndex := -1, 0
	for topicIndex < len(topic) {
		if patternIndex < len(pattern) && pattern[patternIndex] == topic[topicIndex] {
			patternIndex++
			topicIndex++
			continue
		}
		if patternIndex < len(pattern) && pattern[patternIndex] == '*' {
			starIndex = patternIndex
			starTopicIndex = topicIndex
			patternIndex++
			continue
		}
		if starIndex != -1 {
			patternIndex = starIndex + 1
			starTopicIndex++
			topicIndex = starTopicIndex
			continue
		}
		return false
	}
	for patternIndex < len(pattern) && pattern[patternIndex] == '*' {
		patternIndex++
	}
	return patternIndex == len(pattern)
}

func TopicsFromString(s string) Topics {
	return Topics(strings.Split(s, ","))
}
