package memlogstore

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hookdeck/outpost/internal/cursor"
	"github.com/hookdeck/outpost/internal/logstore/driver"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/hookdeck/outpost/internal/pagination"
)

const (
	cursorResourceEvent   = "evt"
	cursorResourceAttempt = "att"
	cursorVersion         = 1

	timeIDLayout = "2006-01-02T15:04:05.000000000Z07:00"
)

// memLogStore is an in-memory implementation of driver.LogStore.
// It serves as a reference implementation and is useful for testing.
type memLogStore struct {
	mu       sync.RWMutex
	events   map[eventKey]*models.Event // keyed by tenant ID and event ID
	attempts []*storedAttempt           // list of all attempts
}

// eventKey identifies an event. Event IDs are only unique within a tenant.
type eventKey struct {
	tenantID string
	eventID  string
}

// storedAttempt is an attempt with the tenant of its log entry's event.
// Like the SQL stores, the store takes an attempt's tenant from its event.
type storedAttempt struct {
	*models.Attempt
	tenantID string
}

func (s *memLogStore) eventOf(a *storedAttempt) *models.Event {
	return s.events[eventKey{a.tenantID, a.EventID}]
}

var _ driver.LogStore = (*memLogStore)(nil)

func NewLogStore() driver.LogStore {
	return &memLogStore{
		events:   make(map[eventKey]*models.Event),
		attempts: make([]*storedAttempt, 0),
	}
}

func (s *memLogStore) ListEvent(ctx context.Context, req driver.ListEventRequest) (driver.ListEventResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	sortOrder := req.SortOrder
	if sortOrder != "asc" && sortOrder != "desc" {
		sortOrder = "desc"
	}

	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}

	// Filter events
	var allEvents []*models.Event
	for _, event := range s.events {
		if !s.matchesEventFilter(event, req) {
			continue
		}
		allEvents = append(allEvents, copyEvent(event))
	}

	// eventWithTimeID pairs an event with its sortable time ID for cursor operations.
	type eventWithTimeID struct {
		event  *models.Event
		timeID string
	}

	// Build list with time IDs
	eventsWithTimeID := make([]eventWithTimeID, len(allEvents))
	for i, e := range allEvents {
		eventsWithTimeID[i] = eventWithTimeID{
			event:  e,
			timeID: makeTimeID(e.Time, e.ID),
		}
	}

	res, err := pagination.Run(ctx, pagination.Config[eventWithTimeID]{
		Limit: limit,
		Order: sortOrder,
		Next:  req.Next,
		Prev:  req.Prev,
		Fetch: func(_ context.Context, q pagination.QueryInput) ([]eventWithTimeID, error) {
			// Sort based on query direction
			isDesc := q.SortDir == "desc"
			sort.Slice(eventsWithTimeID, func(i, j int) bool {
				if isDesc {
					return eventsWithTimeID[i].timeID > eventsWithTimeID[j].timeID
				}
				return eventsWithTimeID[i].timeID < eventsWithTimeID[j].timeID
			})

			// Filter using q.Compare (like SQL WHERE clause)
			var filtered []eventWithTimeID
			for _, e := range eventsWithTimeID {
				// If no cursor, include all items
				// If cursor exists, filter using Compare operator
				if q.CursorPos == "" || compareTimeID(e.timeID, q.Compare, q.CursorPos) {
					filtered = append(filtered, e)
				}
			}

			// Return up to limit items
			if len(filtered) > q.Limit {
				filtered = filtered[:q.Limit]
			}

			result := make([]eventWithTimeID, len(filtered))
			for i, e := range filtered {
				result[i] = eventWithTimeID{
					event:  copyEvent(e.event),
					timeID: e.timeID,
				}
			}
			return result, nil
		},
		Cursor: pagination.Cursor[eventWithTimeID]{
			Encode: func(e eventWithTimeID) string {
				return cursor.Encode(cursorResourceEvent, cursorVersion, e.timeID)
			},
			Decode: func(c string) (string, error) {
				return decodeCursor(c, cursorResourceEvent)
			},
		},
	})
	if err != nil {
		return driver.ListEventResponse{}, err
	}

	// Extract events from results
	data := make([]*models.Event, len(res.Items))
	for i, item := range res.Items {
		data[i] = item.event
	}

	return driver.ListEventResponse{
		Data: data,
		Next: res.Next,
		Prev: res.Prev,
	}, nil
}

func (s *memLogStore) matchesEventFilter(event *models.Event, req driver.ListEventRequest) bool {
	if len(req.TenantIDs) > 0 && !slices.Contains(req.TenantIDs, event.TenantID) {
		return false
	}

	if len(req.EventIDs) > 0 && !slices.Contains(req.EventIDs, event.ID) {
		return false
	}

	if len(req.DestinationIDs) > 0 {
		found := false
		for _, destID := range req.DestinationIDs {
			if slices.Contains(event.MatchedDestinationIDs, destID) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}

	if len(req.Topics) > 0 {
		found := false
		for _, topic := range req.Topics {
			if event.Topic == topic {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}

	if req.TimeFilter.GTE != nil && event.Time.Before(*req.TimeFilter.GTE) {
		return false
	}
	if req.TimeFilter.LTE != nil && event.Time.After(*req.TimeFilter.LTE) {
		return false
	}
	if req.TimeFilter.GT != nil && !event.Time.After(*req.TimeFilter.GT) {
		return false
	}
	if req.TimeFilter.LT != nil && !event.Time.Before(*req.TimeFilter.LT) {
		return false
	}

	return true
}

func (s *memLogStore) InsertMany(ctx context.Context, entries []*models.LogEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, entry := range entries {
		// Insert event (dedupe by tenant and ID, skip retries)
		if entry.Attempt.AttemptNumber <= 1 {
			s.events[eventKey{entry.Event.TenantID, entry.Event.ID}] = copyEvent(entry.Event)
		}

		// Insert attempt (idempotent upsert: match on tenant + event_id + attempt_id)
		a := entry.Attempt
		copied := &storedAttempt{Attempt: copyAttempt(a), tenantID: entry.Event.TenantID}

		found := false
		for i, existing := range s.attempts {
			if existing.tenantID == copied.tenantID && existing.EventID == a.EventID && existing.ID == a.ID {
				s.attempts[i] = copied
				found = true
				break
			}
		}

		if !found {
			s.attempts = append(s.attempts, copied)
		}
	}
	return nil
}

func (s *memLogStore) ListAttempt(ctx context.Context, req driver.ListAttemptRequest) (driver.ListAttemptResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	sortOrder := req.SortOrder
	if sortOrder != "asc" && sortOrder != "desc" {
		sortOrder = "desc"
	}

	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}

	// Filter attempts and build records with events
	var allRecords []*driver.AttemptRecord
	for _, sa := range s.attempts {
		a := sa.Attempt
		event := s.eventOf(sa)
		if event == nil {
			continue // skip orphan attempts
		}
		if !s.matchesAttemptFilter(a, event, req) {
			continue
		}
		allRecords = append(allRecords, &driver.AttemptRecord{
			Attempt: copyAttempt(a),
			Event:   copyEvent(event),
		})
	}

	// attemptRecordWithTimeID pairs an attempt record with its sortable time ID.
	type attemptRecordWithTimeID struct {
		record *driver.AttemptRecord
		timeID string
	}

	// Build list with time IDs (using attempt time)
	recordsWithTimeID := make([]attemptRecordWithTimeID, len(allRecords))
	for i, r := range allRecords {
		recordsWithTimeID[i] = attemptRecordWithTimeID{
			record: r,
			timeID: makeTimeID(r.Attempt.Time, r.Attempt.ID),
		}
	}

	res, err := pagination.Run(ctx, pagination.Config[attemptRecordWithTimeID]{
		Limit: limit,
		Order: sortOrder,
		Next:  req.Next,
		Prev:  req.Prev,
		Fetch: func(_ context.Context, q pagination.QueryInput) ([]attemptRecordWithTimeID, error) {
			// Sort based on query direction
			isDesc := q.SortDir == "desc"
			sort.Slice(recordsWithTimeID, func(i, j int) bool {
				if isDesc {
					return recordsWithTimeID[i].timeID > recordsWithTimeID[j].timeID
				}
				return recordsWithTimeID[i].timeID < recordsWithTimeID[j].timeID
			})

			// Filter using q.Compare (like SQL WHERE clause)
			var filtered []attemptRecordWithTimeID
			for _, r := range recordsWithTimeID {
				// If no cursor, include all items
				// If cursor exists, filter using Compare operator
				if q.CursorPos == "" || compareTimeID(r.timeID, q.Compare, q.CursorPos) {
					filtered = append(filtered, r)
				}
			}

			// Return up to limit items
			if len(filtered) > q.Limit {
				filtered = filtered[:q.Limit]
			}

			result := make([]attemptRecordWithTimeID, len(filtered))
			for i, r := range filtered {
				result[i] = attemptRecordWithTimeID{
					record: &driver.AttemptRecord{
						Attempt: copyAttempt(r.record.Attempt),
						Event:   copyEvent(r.record.Event),
					},
					timeID: r.timeID,
				}
			}
			return result, nil
		},
		Cursor: pagination.Cursor[attemptRecordWithTimeID]{
			Encode: func(r attemptRecordWithTimeID) string {
				return cursor.Encode(cursorResourceAttempt, cursorVersion, r.timeID)
			},
			Decode: func(c string) (string, error) {
				return decodeCursor(c, cursorResourceAttempt)
			},
		},
	})
	if err != nil {
		return driver.ListAttemptResponse{}, err
	}

	// Extract records from results
	data := make([]*driver.AttemptRecord, len(res.Items))
	for i, item := range res.Items {
		data[i] = item.record
		if !slices.Contains(req.Include, driver.FieldEventData) {
			data[i].Event.Data = nil
		}
		if !slices.Contains(req.Include, driver.FieldEventMetadata) {
			data[i].Event.Metadata = nil
		}
		if !slices.Contains(req.Include, driver.FieldResponseData) {
			data[i].Attempt.ResponseData = nil
		}
	}

	return driver.ListAttemptResponse{
		Data: data,
		Next: res.Next,
		Prev: res.Prev,
	}, nil
}

func (s *memLogStore) ListLatestAttempts(ctx context.Context, lookups []driver.LatestAttemptLookup) (map[driver.AttemptKey]*driver.AttemptRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	notBefore := make(map[driver.AttemptKey]time.Time, len(lookups))
	for _, l := range lookups {
		if prev, ok := notBefore[l.Key]; !ok || l.NotBefore.Before(prev) {
			notBefore[l.Key] = l.NotBefore
		}
	}

	latest := make(map[driver.AttemptKey]*models.Attempt, len(notBefore))
	for _, sa := range s.attempts {
		a := sa.Attempt
		event := s.eventOf(sa)
		if event == nil {
			continue
		}
		key := driver.AttemptKey{TenantID: event.TenantID, EventID: a.EventID, DestinationID: a.DestinationID}
		bound, ok := notBefore[key]
		if !ok || a.Time.Before(bound) {
			continue
		}
		if cur := latest[key]; cur == nil || makeTimeID(a.Time, a.ID) > makeTimeID(cur.Time, cur.ID) {
			latest[key] = a
		}
	}

	result := make(map[driver.AttemptKey]*driver.AttemptRecord, len(latest))
	for key, a := range latest {
		result[key] = &driver.AttemptRecord{Attempt: copyAttempt(a), Event: copyEvent(s.events[eventKey{key.TenantID, a.EventID}])}
	}
	return result, nil
}

func (s *memLogStore) RetrieveEvent(ctx context.Context, req driver.RetrieveEventRequest) (*models.Event, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if req.TenantID != "" {
		return copyEvent(s.events[eventKey{req.TenantID, req.EventID}]), nil
	}

	// Without a tenant, return any one event with this ID.
	for key, event := range s.events {
		if key.eventID == req.EventID {
			return copyEvent(event), nil
		}
	}
	return nil, nil
}

func (s *memLogStore) RetrieveAttempt(ctx context.Context, req driver.RetrieveAttemptRequest) (*driver.AttemptRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, sa := range s.attempts {
		a := sa.Attempt
		if a.ID == req.AttemptID {
			event := s.eventOf(sa)
			if event == nil {
				continue
			}
			if req.TenantID != "" && event.TenantID != req.TenantID {
				continue
			}
			return &driver.AttemptRecord{
				Attempt: copyAttempt(a),
				Event:   copyEvent(event),
			}, nil
		}
	}
	return nil, nil
}

func (s *memLogStore) matchesAttemptFilter(a *models.Attempt, event *models.Event, req driver.ListAttemptRequest) bool {
	// Filter by event's tenant ID since attempts don't have tenant_id in the database
	if len(req.TenantIDs) > 0 && !slices.Contains(req.TenantIDs, event.TenantID) {
		return false
	}

	if len(req.EventIDs) > 0 && !slices.Contains(req.EventIDs, a.EventID) {
		return false
	}

	if len(req.DestinationIDs) > 0 {
		found := false
		for _, destID := range req.DestinationIDs {
			if a.DestinationID == destID {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}

	if len(req.DestinationTypes) > 0 && !slices.Contains(req.DestinationTypes, a.DestinationType) {
		return false
	}

	if req.Status != "" && a.Status != req.Status {
		return false
	}

	if len(req.Topics) > 0 {
		found := false
		for _, topic := range req.Topics {
			if event.Topic == topic {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}

	if req.TimeFilter.GTE != nil && a.Time.Before(*req.TimeFilter.GTE) {
		return false
	}
	if req.TimeFilter.LTE != nil && a.Time.After(*req.TimeFilter.LTE) {
		return false
	}
	if req.TimeFilter.GT != nil && !a.Time.After(*req.TimeFilter.GT) {
		return false
	}
	if req.TimeFilter.LT != nil && !a.Time.Before(*req.TimeFilter.LT) {
		return false
	}

	return true
}

func copyEvent(e *models.Event) *models.Event {
	if e == nil {
		return nil
	}
	copied := &models.Event{
		ID:               e.ID,
		TenantID:         e.TenantID,
		Topic:            e.Topic,
		EligibleForRetry: e.EligibleForRetry,
		Time:             e.Time,
	}

	if e.MatchedDestinationIDs != nil {
		copied.MatchedDestinationIDs = make([]string, len(e.MatchedDestinationIDs))
		copy(copied.MatchedDestinationIDs, e.MatchedDestinationIDs)
	} else {
		copied.MatchedDestinationIDs = []string{}
	}

	if e.Metadata != nil {
		copied.Metadata = make(map[string]string, len(e.Metadata))
		for k, v := range e.Metadata {
			copied.Metadata[k] = v
		}
	} else {
		copied.Metadata = map[string]string{}
	}
	if e.Data != nil {
		copied.Data = make([]byte, len(e.Data))
		copy(copied.Data, e.Data)
	}

	return copied
}

func copyAttempt(a *models.Attempt) *models.Attempt {
	if a == nil {
		return nil
	}
	copied := &models.Attempt{
		ID:              a.ID,
		TenantID:        a.TenantID,
		EventID:         a.EventID,
		DestinationID:   a.DestinationID,
		DestinationType: a.DestinationType,
		AttemptNumber:   a.AttemptNumber,
		Manual:          a.Manual,
		Status:          a.Status,
		Time:            a.Time,
		Code:            a.Code,
		MessageID:       a.MessageID,
	}

	if a.LatencyMs != nil {
		v := *a.LatencyMs
		copied.LatencyMs = &v
	}

	if a.ResponseData != nil {
		copied.ResponseData = make(map[string]any, len(a.ResponseData))
		for k, v := range a.ResponseData {
			copied.ResponseData[k] = v
		}
	}

	return copied
}

// makeTimeID creates a sortable string from time and ID, similar to pglogstore's time_id.
// Uses fixed-width nanoseconds to ensure correct string sorting (RFC3339Nano has variable width).
// Format: "2006-01-02T15:04:05.000000000Z_id"
func makeTimeID(t time.Time, id string) string {
	return fmt.Sprintf("%s_%s", t.UTC().Format(timeIDLayout), id)
}

// decodeCursor decodes a cursor of the given resource and checks that its
// position is a time ID.
func decodeCursor(encoded, resource string) (string, error) {
	position, err := cursor.Decode(encoded, resource, cursorVersion)
	if err != nil {
		return "", err
	}
	ts, id, found := strings.Cut(position, "_")
	if !found || ts == "" || id == "" {
		return "", cursor.ErrInvalidCursor
	}
	if t, err := time.Parse(timeIDLayout, ts); err != nil || makeTimeID(t, id) != position {
		return "", fmt.Errorf("%w: invalid timestamp", cursor.ErrInvalidCursor)
	}
	return position, nil
}

// compareTimeID compares two time IDs using the given operator.
func compareTimeID(a, op, b string) bool {
	switch op {
	case "<":
		return a < b
	case ">":
		return a > b
	default:
		return false
	}
}
