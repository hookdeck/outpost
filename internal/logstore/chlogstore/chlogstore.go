package chlogstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/hookdeck/outpost/internal/clickhouse"
	"github.com/hookdeck/outpost/internal/logstore/driver"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/hookdeck/outpost/internal/pagination"
)

// The lists order by DateTime64(3) columns, which keep milliseconds.
var (
	eventCursor   = driver.NewCursor("evt", driver.CursorFormatTimeIDMillis)
	attemptCursor = driver.NewCursor("att", driver.CursorFormatTimeIDMillis)
)

// batchFlushBytes bounds the column buffers of an insert. The driver builds a
// whole block in memory (growing each column by doubling), then encodes and
// compresses it on Send. Flushing every ~1 MiB of appended data sends the rows
// so far as a block of the same INSERT; below min_insert_block_size_bytes the
// server squashes them into one part per table.
const batchFlushBytes = 1 << 20

type logStoreImpl struct {
	chDB          clickhouse.DB
	eventsTable   string
	attemptsTable string
	// noLazySetting is set once the server rejected the lazy materialization setting.
	noLazySetting atomic.Bool
}

var _ driver.LogStore = (*logStoreImpl)(nil)

func NewLogStore(chDB clickhouse.DB, deploymentID string) driver.LogStore {
	prefix := ""
	if deploymentID != "" {
		prefix = deploymentID + "_"
	}
	return &logStoreImpl{
		chDB:          chDB,
		eventsTable:   prefix + "events",
		attemptsTable: prefix + "attempts",
	}
}

// maxDedupIterations caps the number of fetch rounds in fetchAndDedup.
// In practice the loop almost never exceeds 1 iteration (duplicates are rare
// after the write-path fix), but this prevents runaway queries against
// pathological data with extreme duplication.
const maxDedupIterations = 10

// fetchAndDedup queries ClickHouse and deduplicates results by a key. If
// duplicates reduce the result count below the requested limit, it advances
// the cursor and fetches more rows until the limit is met or data is exhausted.
// This avoids LIMIT 1 BY / GROUP BY on large result sets while still hiding
// duplicates from unmerged ReplacingMergeTree parts.
func fetchAndDedup[T any](
	ctx context.Context,
	chDB clickhouse.DB,
	q pagination.QueryInput,
	buildQuery func(pagination.QueryInput) (string, []any, error),
	scan func(clickhouse.Rows) ([]T, error),
	getID func(T) string,
	getCursorPos func(T) string,
) ([]T, error) {
	seen := make(map[string]bool)
	var deduped []T
	cursorPos := q.CursorPos

	for iter := 0; len(deduped) < q.Limit && iter < maxDedupIterations; iter++ {
		qi := pagination.QueryInput{
			Limit:     q.Limit,
			Compare:   q.Compare,
			SortDir:   q.SortDir,
			CursorPos: cursorPos,
		}
		query, args, err := buildQuery(qi)
		if err != nil {
			return nil, err
		}
		rows, err := chDB.Query(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("query failed: %w", err)
		}
		scanned, err := scan(rows)
		rows.Close()
		if err != nil {
			return nil, err
		}

		for _, item := range scanned {
			id := getID(item)
			if !seen[id] {
				seen[id] = true
				deduped = append(deduped, item)
			}
		}

		// Fewer rows than requested means we've exhausted the data.
		if len(scanned) < q.Limit {
			break
		}

		// Advance cursor past last scanned row for next iteration.
		cursorPos = getCursorPos(scanned[len(scanned)-1])
	}

	// Truncate to the requested limit — the last batch may have added
	// more unique items than needed to reach the limit.
	if len(deduped) > q.Limit {
		deduped = deduped[:q.Limit]
	}

	return deduped, nil
}

// eventWithPosition wraps an event with its cursor position data.
type eventWithPosition struct {
	*models.Event
	eventTime time.Time
}

func (e eventWithPosition) cursorPosition() string {
	return driver.CursorPosition(e.eventTime, e.Event.ID)
}

func (s *logStoreImpl) ListEvent(ctx context.Context, req driver.ListEventRequest) (driver.ListEventResponse, error) {
	sortOrder := req.SortOrder
	if sortOrder != "asc" && sortOrder != "desc" {
		sortOrder = "desc"
	}

	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}

	res, err := pagination.Run(ctx, pagination.Config[eventWithPosition]{
		Limit: limit,
		Order: sortOrder,
		Next:  req.Next,
		Prev:  req.Prev,
		Fetch: func(ctx context.Context, q pagination.QueryInput) ([]eventWithPosition, error) {
			return fetchAndDedup(ctx, s.chDB, q, func(qi pagination.QueryInput) (string, []any, error) {
				return buildEventQuery(s.eventsTable, req, qi)
			}, scanEvents, func(e eventWithPosition) string {
				return e.Event.TenantID + "\x00" + e.Event.ID
			}, eventWithPosition.cursorPosition)
		},
		Cursor: pagination.Cursor[eventWithPosition]{
			Encode: func(e eventWithPosition) string {
				return eventCursor.Encode(e.eventTime, e.Event.ID)
			},
			Decode: func(c string) (string, error) {
				return eventCursor.Decode(c)
			},
		},
	})
	if err != nil {
		return driver.ListEventResponse{}, err
	}

	// Extract events from results
	data := make([]*models.Event, len(res.Items))
	for i, item := range res.Items {
		data[i] = item.Event
	}

	return driver.ListEventResponse{
		Data: data,
		Next: res.Next,
		Prev: res.Prev,
	}, nil
}

func buildEventQuery(table string, req driver.ListEventRequest, q pagination.QueryInput) (string, []any, error) {
	var conditions []string
	var args []any

	if len(req.TenantIDs) > 0 {
		conditions = append(conditions, "tenant_id IN ?")
		args = append(args, req.TenantIDs)
	}

	if len(req.EventIDs) > 0 {
		conditions = append(conditions, "event_id IN ?")
		args = append(args, req.EventIDs)
	}

	if len(req.DestinationIDs) > 0 {
		conditions = append(conditions, "hasAny(matched_destination_ids, ?)")
		args = append(args, req.DestinationIDs)
	}

	if len(req.Topics) > 0 {
		conditions = append(conditions, "topic IN ?")
		args = append(args, req.Topics)
	}

	if req.TimeFilter.GTE != nil {
		conditions = append(conditions, "event_time >= ?")
		args = append(args, *req.TimeFilter.GTE)
	}
	if req.TimeFilter.LTE != nil {
		conditions = append(conditions, "event_time <= ?")
		args = append(args, *req.TimeFilter.LTE)
	}
	if req.TimeFilter.GT != nil {
		conditions = append(conditions, "event_time > ?")
		args = append(args, *req.TimeFilter.GT)
	}
	if req.TimeFilter.LT != nil {
		conditions = append(conditions, "event_time < ?")
		args = append(args, *req.TimeFilter.LT)
	}

	if q.CursorPos != "" {
		cursorCond, cursorArgs, err := buildEventCursorCondition(q.Compare, q.CursorPos)
		if err != nil {
			return "", nil, err
		}
		conditions = append(conditions, cursorCond)
		args = append(args, cursorArgs...)
	}

	whereClause := strings.Join(conditions, " AND ")
	if whereClause == "" {
		whereClause = "1=1"
	}

	orderByClause := fmt.Sprintf("ORDER BY event_time %s, event_id %s",
		strings.ToUpper(q.SortDir), strings.ToUpper(q.SortDir))

	query := fmt.Sprintf(`
		SELECT
			event_id,
			tenant_id,
			matched_destination_ids,
			topic,
			eligible_for_retry,
			event_time,
			metadata,
			data
		FROM %s
		WHERE %s
		%s
		LIMIT %d
	`, table, whereClause, orderByClause, q.Limit)

	return query, args, nil
}

// nonNilData returns data scanned from the data column, with an empty column
// as empty, non-nil data. The driver points a scanned json.RawMessage at its
// own copy of the row, so the data is used without another copy and is
// read-only.
func nonNilData(data json.RawMessage) json.RawMessage {
	if data == nil {
		return json.RawMessage{}
	}
	return data
}

func scanEvents(rows clickhouse.Rows) ([]eventWithPosition, error) {
	var results []eventWithPosition
	for rows.Next() {
		var (
			eventID               string
			tenantID              string
			matchedDestinationIDs []string
			topic                 string
			eligibleForRetry      bool
			eventTime             time.Time
			metadataStr           string
			data                  json.RawMessage
		)

		err := rows.Scan(
			&eventID,
			&tenantID,
			&matchedDestinationIDs,
			&topic,
			&eligibleForRetry,
			&eventTime,
			&metadataStr,
			&data,
		)
		if err != nil {
			return nil, fmt.Errorf("scan failed: %w", err)
		}

		var metadata map[string]string

		if metadataStr != "" {
			if err := json.Unmarshal([]byte(metadataStr), &metadata); err != nil {
				return nil, fmt.Errorf("failed to unmarshal metadata: %w", err)
			}
		}

		if matchedDestinationIDs == nil {
			matchedDestinationIDs = []string{}
		}

		results = append(results, eventWithPosition{
			Event: &models.Event{
				ID:                    eventID,
				TenantID:              tenantID,
				MatchedDestinationIDs: matchedDestinationIDs,
				Topic:                 topic,
				EligibleForRetry:      eligibleForRetry,
				Time:                  eventTime,
				Data:                  nonNilData(data),
				Metadata:              metadata,
			},
			eventTime: eventTime,
		})
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error: %w", err)
	}

	return results, nil
}

func buildEventCursorCondition(compare, position string) (string, []any, error) {
	eventTime, eventID, err := driver.ParseCursorPosition(position)
	if err != nil {
		return "", nil, err
	}

	condition := fmt.Sprintf(`(
		event_time %s fromUnixTimestamp64Milli(?)
		OR (event_time = fromUnixTimestamp64Milli(?) AND event_id %s ?)
	)`, compare, compare)

	return condition, []any{eventTime.UnixMilli(), eventTime.UnixMilli(), eventID}, nil
}

// attemptRecordWithPosition wraps an attempt record with its cursor position data.
type attemptRecordWithPosition struct {
	*driver.AttemptRecord
	attemptTime time.Time
	err         error // row couldn't be decoded; only the attempt's key fields and time are set
}

// decodeError is a row that was read but couldn't be decoded.
type decodeError struct{ err error }

func (e *decodeError) Error() string { return e.err.Error() }
func (e *decodeError) Unwrap() error { return e.err }

func (ar attemptRecordWithPosition) cursorPosition() string {
	return driver.CursorPosition(ar.attemptTime, ar.Attempt.ID)
}

func (s *logStoreImpl) ListAttempt(ctx context.Context, req driver.ListAttemptRequest) (driver.ListAttemptResponse, error) {
	sortOrder := req.SortOrder
	if sortOrder != "asc" && sortOrder != "desc" {
		sortOrder = "desc"
	}

	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}

	res, err := pagination.Run(ctx, pagination.Config[attemptRecordWithPosition]{
		Limit: limit,
		Order: sortOrder,
		Next:  req.Next,
		Prev:  req.Prev,
		Fetch: func(ctx context.Context, q pagination.QueryInput) ([]attemptRecordWithPosition, error) {
			return fetchAndDedup(ctx, s.chDB, q, func(qi pagination.QueryInput) (string, []any, error) {
				return buildAttemptQuery(s.attemptsTable, req, qi)
			}, scanListedAttemptRecords, func(ar attemptRecordWithPosition) string {
				return ar.Attempt.ID
			}, attemptRecordWithPosition.cursorPosition)
		},
		Cursor: pagination.Cursor[attemptRecordWithPosition]{
			Encode: func(ar attemptRecordWithPosition) string {
				return attemptCursor.Encode(ar.attemptTime, ar.Attempt.ID)
			},
			Decode: func(c string) (string, error) {
				return attemptCursor.Decode(c)
			},
		},
	})
	if err != nil {
		return driver.ListAttemptResponse{}, err
	}

	// Extract attempt records from results
	data := make([]*driver.AttemptRecord, len(res.Items))
	for i, item := range res.Items {
		data[i] = item.AttemptRecord
	}

	return driver.ListAttemptResponse{
		Data: data,
		Next: res.Next,
		Prev: res.Prev,
	}, nil
}

func buildAttemptQuery(table string, req driver.ListAttemptRequest, q pagination.QueryInput) (string, []any, error) {
	var conditions []string
	var args []any

	if len(req.TenantIDs) > 0 {
		conditions = append(conditions, "tenant_id IN ?")
		args = append(args, req.TenantIDs)
	}

	if len(req.EventIDs) > 0 {
		conditions = append(conditions, "event_id IN ?")
		args = append(args, req.EventIDs)
	}

	if len(req.DestinationIDs) > 0 {
		conditions = append(conditions, "destination_id IN ?")
		args = append(args, req.DestinationIDs)
	}

	if len(req.DestinationTypes) > 0 {
		conditions = append(conditions, "destination_type IN ?")
		args = append(args, req.DestinationTypes)
	}

	if req.Status != "" {
		conditions = append(conditions, "status = ?")
		args = append(args, req.Status)
	}

	if len(req.Topics) > 0 {
		conditions = append(conditions, "topic IN ?")
		args = append(args, req.Topics)
	}

	if req.TimeFilter.GTE != nil {
		conditions = append(conditions, "attempt_time >= ?")
		args = append(args, *req.TimeFilter.GTE)
	}
	if req.TimeFilter.LTE != nil {
		conditions = append(conditions, "attempt_time <= ?")
		args = append(args, *req.TimeFilter.LTE)
	}
	if req.TimeFilter.GT != nil {
		conditions = append(conditions, "attempt_time > ?")
		args = append(args, *req.TimeFilter.GT)
	}
	if req.TimeFilter.LT != nil {
		conditions = append(conditions, "attempt_time < ?")
		args = append(args, *req.TimeFilter.LT)
	}

	if q.CursorPos != "" {
		cursorCond, cursorArgs, err := buildAttemptCursorCondition(q.Compare, q.CursorPos)
		if err != nil {
			return "", nil, err
		}
		conditions = append(conditions, cursorCond)
		args = append(args, cursorArgs...)
	}

	whereClause := strings.Join(conditions, " AND ")
	if whereClause == "" {
		whereClause = "1=1"
	}

	orderByClause := fmt.Sprintf("ORDER BY attempt_time %s, attempt_id %s",
		strings.ToUpper(q.SortDir), strings.ToUpper(q.SortDir))

	// Unaliased: a ClickHouse alias is visible in WHERE and would shadow the column.
	payloadColumn := func(column string, field driver.Field) string {
		if !slices.Contains(req.Include, field) {
			return "''"
		}
		return column
	}

	query := fmt.Sprintf(`
		SELECT
			event_id,
			tenant_id,
			destination_id,
			destination_type,
			topic,
			eligible_for_retry,
			event_time,
			%s,
			%s,
			attempt_id,
			status,
			attempt_time,
			code,
			%s,
			manual,
			attempt_number,
			latency_ms
		FROM %s
		WHERE %s
		%s
		LIMIT %d
	`,
		payloadColumn("metadata", driver.FieldEventMetadata),
		payloadColumn("data", driver.FieldEventData),
		payloadColumn("response_data", driver.FieldResponseData),
		table, whereClause, orderByClause, q.Limit)

	return query, args, nil
}

// scanListedAttemptRecords fails on the first row that can't be decoded.
func scanListedAttemptRecords(rows clickhouse.Rows) ([]attemptRecordWithPosition, error) {
	records, err := scanAttemptRecords(rows)
	if err != nil {
		return nil, err
	}
	for _, r := range records {
		if r.err != nil {
			return nil, r.err
		}
	}
	return records, nil
}

func scanAttemptRecords(rows clickhouse.Rows) ([]attemptRecordWithPosition, error) {
	var results []attemptRecordWithPosition
	for rows.Next() {
		var (
			eventID          string
			tenantID         string
			destinationID    string
			destinationType  string
			topic            string
			eligibleForRetry bool
			eventTime        time.Time
			metadataStr      string
			data             json.RawMessage
			attemptID        string
			status           string
			attemptTime      time.Time
			code             string
			responseDataStr  string
			manual           bool
			attemptNumber    uint32
			latencyMs        *uint32
		)

		err := rows.Scan(
			&eventID,
			&tenantID,
			&destinationID,
			&destinationType,
			&topic,
			&eligibleForRetry,
			&eventTime,
			&metadataStr,
			&data,
			&attemptID,
			&status,
			&attemptTime,
			&code,
			&responseDataStr,
			&manual,
			&attemptNumber,
			&latencyMs,
		)
		if err != nil {
			return nil, fmt.Errorf("scan failed: %w", err)
		}

		var metadata map[string]string
		var responseData map[string]any
		var decodeErr error

		if metadataStr != "" {
			if err := json.Unmarshal([]byte(metadataStr), &metadata); err != nil {
				decodeErr = &decodeError{fmt.Errorf("failed to unmarshal metadata: %w", err)}
			}
		}
		if decodeErr == nil && responseDataStr != "" {
			if err := json.Unmarshal([]byte(responseDataStr), &responseData); err != nil {
				decodeErr = &decodeError{fmt.Errorf("failed to unmarshal response_data: %w", err)}
			}
		}
		if decodeErr != nil {
			results = append(results, attemptRecordWithPosition{
				AttemptRecord: &driver.AttemptRecord{
					Attempt: &models.Attempt{
						ID:            attemptID,
						TenantID:      tenantID,
						EventID:       eventID,
						DestinationID: destinationID,
						Time:          attemptTime,
					},
				},
				attemptTime: attemptTime,
				err:         decodeErr,
			})
			continue
		}

		results = append(results, attemptRecordWithPosition{
			AttemptRecord: &driver.AttemptRecord{
				Attempt: &models.Attempt{
					ID:              attemptID,
					TenantID:        tenantID,
					EventID:         eventID,
					DestinationID:   destinationID,
					DestinationType: destinationType,
					AttemptNumber:   int(attemptNumber),
					Manual:          manual,
					Status:          status,
					Time:            attemptTime,
					Code:            code,
					ResponseData:    responseData,
					LatencyMs:       latencyFromCH(latencyMs),
				},
				Event: &models.Event{
					ID:               eventID,
					TenantID:         tenantID,
					DestinationID:    destinationID,
					Topic:            topic,
					EligibleForRetry: eligibleForRetry,
					Time:             eventTime,
					Data:             nonNilData(data),
					Metadata:         metadata,
				},
			},
			attemptTime: attemptTime,
		})
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error: %w", err)
	}

	return results, nil
}

func (s *logStoreImpl) RetrieveEvent(ctx context.Context, req driver.RetrieveEventRequest) (*models.Event, error) {
	var conditions []string
	var args []any

	if req.TenantID != "" {
		conditions = append(conditions, "tenant_id = ?")
		args = append(args, req.TenantID)
	}

	conditions = append(conditions, "event_id = ?")
	args = append(args, req.EventID)

	whereClause := strings.Join(conditions, " AND ")

	query := fmt.Sprintf(`
		SELECT
			event_id,
			tenant_id,
			matched_destination_ids,
			topic,
			eligible_for_retry,
			event_time,
			metadata,
			data
		FROM %s
		WHERE %s
		LIMIT 1`, s.eventsTable, whereClause)

	row := s.chDB.QueryRow(ctx, query, args...)

	var metadataStr string
	var data json.RawMessage
	event := &models.Event{}

	if err := row.Scan(
		&event.ID,
		&event.TenantID,
		&event.MatchedDestinationIDs,
		&event.Topic,
		&event.EligibleForRetry,
		&event.Time,
		&metadataStr,
		&data,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("scan failed: %w", err)
	}

	if metadataStr != "" {
		if err := json.Unmarshal([]byte(metadataStr), &event.Metadata); err != nil {
			return nil, fmt.Errorf("failed to unmarshal metadata: %w", err)
		}
	}
	if len(data) > 0 {
		event.Data = data // Read-only, see nonNilData.
	}

	if event.MatchedDestinationIDs == nil {
		event.MatchedDestinationIDs = []string{}
	}

	return event, nil
}

func (s *logStoreImpl) RetrieveAttempt(ctx context.Context, req driver.RetrieveAttemptRequest) (*driver.AttemptRecord, error) {
	var conditions []string
	var args []any

	if req.TenantID != "" {
		conditions = append(conditions, "tenant_id = ?")
		args = append(args, req.TenantID)
	}

	conditions = append(conditions, "attempt_id = ?")
	args = append(args, req.AttemptID)

	whereClause := strings.Join(conditions, " AND ")

	query := fmt.Sprintf(`
		SELECT
			event_id,
			tenant_id,
			destination_id,
			destination_type,
			topic,
			eligible_for_retry,
			event_time,
			metadata,
			data,
			attempt_id,
			status,
			attempt_time,
			code,
			response_data,
			manual,
			attempt_number,
			latency_ms
		FROM %s
		WHERE %s
		LIMIT 1`, s.attemptsTable, whereClause)

	row := s.chDB.QueryRow(ctx, query, args...)

	var (
		eventID          string
		tenantID         string
		destinationID    string
		destinationType  string
		topic            string
		eligibleForRetry bool
		eventTime        time.Time
		metadataStr      string
		data             json.RawMessage
		attemptID        string
		status           string
		attemptTime      time.Time
		code             string
		responseDataStr  string
		manual           bool
		attemptNumber    uint32
		latencyMs        *uint32
	)

	err := row.Scan(
		&eventID,
		&tenantID,
		&destinationID,
		&destinationType,
		&topic,
		&eligibleForRetry,
		&eventTime,
		&metadataStr,
		&data,
		&attemptID,
		&status,
		&attemptTime,
		&code,
		&responseDataStr,
		&manual,
		&attemptNumber,
		&latencyMs,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("scan failed: %w", err)
	}

	var metadata map[string]string
	var responseData map[string]any

	if metadataStr != "" {
		if err := json.Unmarshal([]byte(metadataStr), &metadata); err != nil {
			return nil, fmt.Errorf("failed to unmarshal metadata: %w", err)
		}
	}
	if responseDataStr != "" {
		if err := json.Unmarshal([]byte(responseDataStr), &responseData); err != nil {
			return nil, fmt.Errorf("failed to unmarshal response_data: %w", err)
		}
	}

	return &driver.AttemptRecord{
		Attempt: &models.Attempt{
			ID:              attemptID,
			TenantID:        tenantID,
			EventID:         eventID,
			DestinationID:   destinationID,
			DestinationType: destinationType,
			AttemptNumber:   int(attemptNumber),
			Manual:          manual,
			Status:          status,
			Time:            attemptTime,
			Code:            code,
			ResponseData:    responseData,
			LatencyMs:       latencyFromCH(latencyMs),
		},
		Event: &models.Event{
			ID:               eventID,
			TenantID:         tenantID,
			DestinationID:    destinationID,
			Topic:            topic,
			EligibleForRetry: eligibleForRetry,
			Time:             eventTime,
			Data:             nonNilData(data),
			Metadata:         metadata,
		},
	}, nil
}

func (s *logStoreImpl) InsertMany(ctx context.Context, entries []*models.LogEntry) error {
	if len(entries) == 0 {
		return nil
	}

	// Collapse intra-batch duplicates. ReplacingMergeTree would eventually
	// merge them away, but redundant rows cost merge overhead and surface as
	// transient duplicate reads until compaction runs.
	entries = driver.DedupeEntriesByAttemptID(entries)

	// Extract and dedupe events by tenant and ID, skipping retry attempts.
	// Retries (AttemptNumber > 1) carry identical event data — the event row
	// already exists from the first attempt's batch.
	eventMap := make(map[[2]string]*models.Event)
	for _, entry := range entries {
		if entry.Attempt.AttemptNumber <= 1 {
			eventMap[[2]string{entry.Event.TenantID, entry.Event.ID}] = entry.Event
		}
	}

	if len(eventMap) > 0 {
		if err := s.insertEvents(ctx, eventMap); err != nil {
			return err
		}
	}

	// Insert attempts with their paired event data
	attemptBatch, err := s.chDB.PrepareBatch(ctx,
		fmt.Sprintf(`INSERT INTO %s (
			event_id, tenant_id, destination_id, destination_type, topic, eligible_for_retry, event_time, metadata, data,
			attempt_id, status, attempt_time, code, response_data, manual, attempt_number, latency_ms
		)`, s.attemptsTable),
	)
	if err != nil {
		return fmt.Errorf("prepare attempts batch failed: %w", err)
	}
	defer attemptBatch.Abort()

	var pending int
	for _, entry := range entries {
		event := entry.Event
		a := entry.Attempt

		// Same as insertEvents: keep nil metadata as an empty object.
		eventMetadata := event.Metadata
		if eventMetadata == nil {
			eventMetadata = map[string]string{}
		}
		metadataJSON, err := json.Marshal(eventMetadata)
		if err != nil {
			return fmt.Errorf("failed to marshal metadata: %w", err)
		}
		responseDataJSON, err := json.Marshal(a.ResponseData)
		if err != nil {
			return fmt.Errorf("failed to marshal response_data: %w", err)
		}

		if err := attemptBatch.Append(
			a.EventID,
			event.TenantID,
			a.DestinationID,
			a.DestinationType,
			event.Topic,
			event.EligibleForRetry,
			event.Time,
			string(metadataJSON),
			event.Data,
			a.ID,
			a.Status,
			a.Time,
			a.Code,
			string(responseDataJSON),
			a.Manual,
			uint32(a.AttemptNumber),
			latencyToCH(a.LatencyMs),
		); err != nil {
			return fmt.Errorf("attempts batch append failed: %w", err)
		}
		if err := flushWhenFull(ctx, attemptBatch, &pending, len(event.Data)+len(metadataJSON)+len(responseDataJSON)); err != nil {
			return fmt.Errorf("attempts batch flush failed: %w", err)
		}
	}

	// Send on a cancelled ctx still commits the blocks flushed so far; Abort
	// commits nothing.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("attempts batch send skipped: %w", err)
	}
	if err := attemptBatch.Send(); err != nil {
		return fmt.Errorf("attempts batch send failed: %w", err)
	}

	return nil
}

func (s *logStoreImpl) insertEvents(ctx context.Context, eventMap map[[2]string]*models.Event) error {
	eventBatch, err := s.chDB.PrepareBatch(ctx,
		fmt.Sprintf(`INSERT INTO %s (
			event_id, tenant_id, matched_destination_ids, topic, eligible_for_retry, event_time, metadata, data
		)`, s.eventsTable),
	)
	if err != nil {
		return fmt.Errorf("prepare events batch failed: %w", err)
	}
	defer eventBatch.Abort()

	var pending int
	for _, e := range eventMap {
		// Normalize nil metadata to an empty object so it round-trips as
		// a non-nil empty map, consistent with the Postgres backend.
		metadata := e.Metadata
		if metadata == nil {
			metadata = map[string]string{}
		}
		metadataJSON, err := json.Marshal(metadata)
		if err != nil {
			return fmt.Errorf("failed to marshal metadata: %w", err)
		}
		matched := e.MatchedDestinationIDs
		if matched == nil {
			matched = []string{}
		}
		if err := eventBatch.Append(
			e.ID,
			e.TenantID,
			matched,
			e.Topic,
			e.EligibleForRetry,
			e.Time,
			string(metadataJSON),
			e.Data,
		); err != nil {
			return fmt.Errorf("events batch append failed: %w", err)
		}
		if err := flushWhenFull(ctx, eventBatch, &pending, len(e.Data)+len(metadataJSON)); err != nil {
			return fmt.Errorf("events batch flush failed: %w", err)
		}
	}

	// See the attempts batch: Send on a cancelled ctx would commit flushed blocks.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("events batch send skipped: %w", err)
	}
	if err := eventBatch.Send(); err != nil {
		return fmt.Errorf("events batch send failed: %w", err)
	}
	return nil
}

// flushWhenFull adds n appended bytes to pending and, once they reach
// batchFlushBytes, sends the rows buffered so far as one block of the same
// INSERT. Flush does not watch ctx, so it is checked first.
func flushWhenFull(ctx context.Context, batch chdriver.Batch, pending *int, n int) error {
	*pending += n
	if *pending < batchFlushBytes {
		return nil
	}
	*pending = 0
	if err := ctx.Err(); err != nil {
		return err
	}
	return batch.Flush()
}

func buildAttemptCursorCondition(compare, position string) (string, []any, error) {
	attemptTime, attemptID, err := driver.ParseCursorPosition(position)
	if err != nil {
		return "", nil, err
	}

	condition := fmt.Sprintf(`(
		attempt_time %s fromUnixTimestamp64Milli(?)
		OR (attempt_time = fromUnixTimestamp64Milli(?) AND attempt_id %s ?)
	)`, compare, compare)

	return condition, []any{attemptTime.UnixMilli(), attemptTime.UnixMilli(), attemptID}, nil
}

// latencyToCH maps the model's *int64 to the Nullable(UInt32) column, clamping
// out-of-range values.
func latencyToCH(ms *int64) *uint32 {
	if ms == nil {
		return nil
	}
	v := *ms
	if v < 0 {
		v = 0
	}
	if v > math.MaxUint32 {
		v = math.MaxUint32
	}
	u := uint32(v)
	return &u
}

func latencyFromCH(ms *uint32) *int64 {
	if ms == nil {
		return nil
	}
	v := int64(*ms)
	return &v
}
