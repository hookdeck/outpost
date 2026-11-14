package pglogstore

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hookdeck/outpost/internal/logstore/driver"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/hookdeck/outpost/internal/pagination"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The lists order by a timestamptz column, which keeps microseconds.
var (
	eventCursor   = driver.NewCursor("evt", driver.CursorFormatTimeIDMicros)
	attemptCursor = driver.NewCursor("att", driver.CursorFormatTimeIDMicros)
)

type logStore struct {
	db *pgxpool.Pool
}

func NewLogStore(db *pgxpool.Pool) driver.LogStore {
	return &logStore{
		db: db,
	}
}

// eventWithPosition wraps an event with its cursor position data.
type eventWithPosition struct {
	*models.Event
	eventTime time.Time
}

// attemptRecordWithPosition wraps an attempt record with its cursor position data.
type attemptRecordWithPosition struct {
	*driver.AttemptRecord
	attemptTime time.Time
	err         error // row couldn't be decoded; only the attempt's key fields and time are set
}

func (s *logStore) ListEvent(ctx context.Context, req driver.ListEventRequest) (driver.ListEventResponse, error) {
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
			query, args, err := buildEventQuery(req, q)
			if err != nil {
				return nil, err
			}
			rows, err := s.db.Query(ctx, query, args...)
			if err != nil {
				return nil, fmt.Errorf("query failed: %w", err)
			}
			defer rows.Close()
			return scanEvents(rows)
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

func buildEventQuery(req driver.ListEventRequest, q pagination.QueryInput) (string, []any, error) {
	var conditions []string
	var args []any
	argNum := 1

	if len(req.TenantIDs) > 0 {
		cond, arg := matchAny("tenant_id", req.TenantIDs, argNum)
		conditions = append(conditions, cond)
		args = append(args, arg)
		argNum++
	}

	if len(req.EventIDs) > 0 {
		cond, arg := matchAny("id", req.EventIDs, argNum)
		conditions = append(conditions, cond)
		args = append(args, arg)
		argNum++
	}

	if len(req.DestinationIDs) > 0 {
		conditions = append(conditions, fmt.Sprintf("matched_destination_ids && $%d::text[]", argNum))
		args = append(args, req.DestinationIDs)
		argNum++
	}

	if len(req.Topics) > 0 {
		cond, arg := matchAny("topic", req.Topics, argNum)
		conditions = append(conditions, cond)
		args = append(args, arg)
		argNum++
	}

	if req.TimeFilter.GTE != nil {
		conditions = append(conditions, fmt.Sprintf("time >= $%d", argNum))
		args = append(args, *req.TimeFilter.GTE)
		argNum++
	}
	if req.TimeFilter.LTE != nil {
		conditions = append(conditions, fmt.Sprintf("time <= $%d", argNum))
		args = append(args, *req.TimeFilter.LTE)
		argNum++
	}
	if req.TimeFilter.GT != nil {
		conditions = append(conditions, fmt.Sprintf("time > $%d", argNum))
		args = append(args, *req.TimeFilter.GT)
		argNum++
	}
	if req.TimeFilter.LT != nil {
		conditions = append(conditions, fmt.Sprintf("time < $%d", argNum))
		args = append(args, *req.TimeFilter.LT)
		argNum++
	}

	if q.CursorPos != "" {
		cursorCond, cursorArgs, err := buildEventCursorCondition(q.Compare, q.CursorPos, argNum)
		if err != nil {
			return "", nil, err
		}
		conditions = append(conditions, cursorCond)
		args = append(args, cursorArgs...)
		argNum += len(cursorArgs)
	}

	whereClause := strings.Join(conditions, " AND ")
	if whereClause == "" {
		whereClause = "1=1"
	}

	orderByClause := fmt.Sprintf("ORDER BY time %s, id %s",
		strings.ToUpper(q.SortDir), strings.ToUpper(q.SortDir))

	query := fmt.Sprintf(`
		SELECT
			id,
			tenant_id,
			matched_destination_ids,
			time,
			topic,
			eligible_for_retry,
			data,
			metadata
		FROM events
		WHERE %s
		%s
		LIMIT $%d
	`, whereClause, orderByClause, argNum)

	args = append(args, q.Limit)

	return query, args, nil
}

func buildEventCursorCondition(compare, position string, argOffset int) (string, []any, error) {
	eventTime, eventID, err := driver.ParseCursorPosition(position)
	if err != nil {
		return "", nil, err
	}

	// A row comparison is one index seek on (time, id) and on every
	// (..., time DESC, id DESC) index; the expanded OR form is only a filter,
	// so each page re-walked every newer row.
	condition := fmt.Sprintf(`(time, id) %s ($%d, $%d)`, compare, argOffset, argOffset+1)

	return condition, []any{eventTime, eventID}, nil
}

func scanEvents(rows pgx.Rows) ([]eventWithPosition, error) {
	var results []eventWithPosition
	for rows.Next() {
		var (
			id                    string
			tenantID              string
			matchedDestinationIDs []string
			eventTime             time.Time
			topic                 string
			eligibleForRetry      bool
			data                  string
			metadata              map[string]string
		)

		if err := rows.Scan(
			&id,
			&tenantID,
			&matchedDestinationIDs,
			&eventTime,
			&topic,
			&eligibleForRetry,
			&data,
			&metadata,
		); err != nil {
			return nil, fmt.Errorf("scan failed: %w", err)
		}

		// Normalize to UTC for consistent behavior across backends.
		eventTime = eventTime.UTC()

		if matchedDestinationIDs == nil {
			matchedDestinationIDs = []string{}
		}

		results = append(results, eventWithPosition{
			Event: &models.Event{
				ID:                    id,
				TenantID:              tenantID,
				MatchedDestinationIDs: matchedDestinationIDs,
				Topic:                 topic,
				EligibleForRetry:      eligibleForRetry,
				Time:                  eventTime,
				Data:                  []byte(data),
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

func (s *logStore) ListAttempt(ctx context.Context, req driver.ListAttemptRequest) (driver.ListAttemptResponse, error) {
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
			query, args, err := buildAttemptQuery(req, q)
			if err != nil {
				return nil, err
			}
			rows, err := s.db.Query(ctx, query, args...)
			if err != nil {
				return nil, fmt.Errorf("query failed: %w", err)
			}
			defer rows.Close()
			return scanListedAttemptRecords(rows)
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

func buildAttemptQuery(req driver.ListAttemptRequest, q pagination.QueryInput) (string, []any, error) {
	var conditions []string
	var args []any
	argNum := 1

	if len(req.TenantIDs) > 0 {
		cond, arg := matchAny("tenant_id", req.TenantIDs, argNum)
		conditions = append(conditions, cond)
		args = append(args, arg)
		argNum++
	}

	if len(req.EventIDs) > 0 {
		cond, arg := matchAny("event_id", req.EventIDs, argNum)
		conditions = append(conditions, cond)
		args = append(args, arg)
		argNum++
	}

	if len(req.DestinationIDs) > 0 {
		cond, arg := matchAny("destination_id", req.DestinationIDs, argNum)
		conditions = append(conditions, cond)
		args = append(args, arg)
		argNum++
	}

	if len(req.DestinationTypes) > 0 {
		cond, arg := matchAny("destination_type", req.DestinationTypes, argNum)
		conditions = append(conditions, cond)
		args = append(args, arg)
		argNum++
	}

	if req.Status != "" {
		conditions = append(conditions, fmt.Sprintf("status = $%d", argNum))
		args = append(args, req.Status)
		argNum++
	}

	if len(req.Topics) > 0 {
		cond, arg := matchAny("topic", req.Topics, argNum)
		conditions = append(conditions, cond)
		args = append(args, arg)
		argNum++
	}

	if req.TimeFilter.GTE != nil {
		conditions = append(conditions, fmt.Sprintf("time >= $%d", argNum))
		args = append(args, *req.TimeFilter.GTE)
		argNum++
	}
	if req.TimeFilter.LTE != nil {
		conditions = append(conditions, fmt.Sprintf("time <= $%d", argNum))
		args = append(args, *req.TimeFilter.LTE)
		argNum++
	}
	if req.TimeFilter.GT != nil {
		conditions = append(conditions, fmt.Sprintf("time > $%d", argNum))
		args = append(args, *req.TimeFilter.GT)
		argNum++
	}
	if req.TimeFilter.LT != nil {
		conditions = append(conditions, fmt.Sprintf("time < $%d", argNum))
		args = append(args, *req.TimeFilter.LT)
		argNum++
	}

	if q.CursorPos != "" {
		cursorCond, cursorArgs, err := buildAttemptCursorCondition(q.Compare, q.CursorPos, argNum)
		if err != nil {
			return "", nil, err
		}
		conditions = append(conditions, cursorCond)
		args = append(args, cursorArgs...)
		argNum += len(cursorArgs)
	}

	whereClause := strings.Join(conditions, " AND ")
	if whereClause == "" {
		whereClause = "1=1"
	}

	orderByClause := fmt.Sprintf("ORDER BY time %s, id %s",
		strings.ToUpper(q.SortDir), strings.ToUpper(q.SortDir))

	payloadColumn := func(column, empty string, field driver.Field) string {
		if !slices.Contains(req.Include, field) {
			return empty
		}
		return column
	}

	query := fmt.Sprintf(`
		SELECT
			id,
			event_id,
			tenant_id,
			destination_id,
			destination_type,
			topic,
			status,
			time,
			attempt_number,
			manual,
			code,
			%s,
			event_time,
			eligible_for_retry,
			%s,
			%s,
			latency_ms,
			message_id
		FROM attempts
		WHERE %s
		%s
		LIMIT $%d
	`,
		payloadColumn("response_data", "''::text", driver.FieldResponseData),
		payloadColumn("event_data", "''::text", driver.FieldEventData),
		payloadColumn("event_metadata", "NULL::jsonb", driver.FieldEventMetadata),
		whereClause, orderByClause, argNum)

	args = append(args, q.Limit)

	return query, args, nil
}

func buildAttemptCursorCondition(compare, position string, argOffset int) (string, []any, error) {
	attemptTime, attemptID, err := driver.ParseCursorPosition(position)
	if err != nil {
		return "", nil, err
	}

	// Row comparison: see buildEventCursorCondition.
	condition := fmt.Sprintf(`(time, id) %s ($%d, $%d)`, compare, argOffset, argOffset+1)

	return condition, []any{attemptTime, attemptID}, nil
}

// scanListedAttemptRecords fails on the first row that can't be decoded.
func scanListedAttemptRecords(rows pgx.Rows) ([]attemptRecordWithPosition, error) {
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

func scanAttemptRecords(rows pgx.Rows) ([]attemptRecordWithPosition, error) {
	var results []attemptRecordWithPosition
	for rows.Next() {
		var (
			id               string
			eventID          string
			tenantID         string
			destinationID    string
			destinationType  string
			topic            string
			status           string
			attemptTime      time.Time
			attemptNumber    int
			manual           bool
			code             string
			responseDataStr  string
			eventTime        time.Time
			eligibleForRetry bool
			eventData        string
			eventMetadataRaw []byte
			latencyMs        *int64
			messageID        string
		)

		if err := rows.Scan(
			&id,
			&eventID,
			&tenantID,
			&destinationID,
			&destinationType,
			&topic,
			&status,
			&attemptTime,
			&attemptNumber,
			&manual,
			&code,
			&responseDataStr,
			&eventTime,
			&eligibleForRetry,
			&eventData,
			&eventMetadataRaw,
			&latencyMs,
			&messageID,
		); err != nil {
			return nil, fmt.Errorf("scan failed: %w", err)
		}

		// Normalize to UTC for consistent behavior across backends.
		attemptTime = attemptTime.UTC()
		eventTime = eventTime.UTC()

		var eventMetadata map[string]string
		var responseData map[string]any
		var decodeErr error
		if len(eventMetadataRaw) > 0 {
			if err := json.Unmarshal(eventMetadataRaw, &eventMetadata); err != nil {
				decodeErr = fmt.Errorf("failed to unmarshal metadata: %w", err)
			}
		}
		if decodeErr == nil && responseDataStr != "" {
			if err := json.Unmarshal([]byte(responseDataStr), &responseData); err != nil {
				decodeErr = fmt.Errorf("failed to unmarshal response_data: %w", err)
			}
		}
		if decodeErr != nil {
			results = append(results, attemptRecordWithPosition{
				AttemptRecord: &driver.AttemptRecord{
					Attempt: &models.Attempt{
						ID:            id,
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
					ID:              id,
					TenantID:        tenantID,
					EventID:         eventID,
					DestinationID:   destinationID,
					DestinationType: destinationType,
					AttemptNumber:   attemptNumber,
					Manual:          manual,
					Status:          status,
					Time:            attemptTime,
					Code:            code,
					ResponseData:    responseData,
					LatencyMs:       latencyMs,
					MessageID:       messageID,
				},
				Event: &models.Event{
					ID:               eventID,
					TenantID:         tenantID,
					DestinationID:    destinationID,
					Topic:            topic,
					EligibleForRetry: eligibleForRetry,
					Time:             eventTime,
					Data:             []byte(eventData),
					Metadata:         eventMetadata,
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

func (s *logStore) RetrieveEvent(ctx context.Context, req driver.RetrieveEventRequest) (*models.Event, error) {
	var conditions []string
	var args []any
	argNum := 1

	if req.TenantID != "" {
		conditions = append(conditions, fmt.Sprintf("tenant_id = $%d", argNum))
		args = append(args, req.TenantID)
		argNum++
	}

	conditions = append(conditions, fmt.Sprintf("id = $%d", argNum))
	args = append(args, req.EventID)

	whereClause := strings.Join(conditions, " AND ")

	query := fmt.Sprintf(`
		SELECT
			id,
			tenant_id,
			matched_destination_ids,
			topic,
			eligible_for_retry,
			time,
			metadata,
			data
		FROM events
		WHERE %s
		LIMIT 1`, whereClause)

	row := s.db.QueryRow(ctx, query, args...)

	event := &models.Event{}
	var dataStr string
	err := row.Scan(
		&event.ID,
		&event.TenantID,
		&event.MatchedDestinationIDs,
		&event.Topic,
		&event.EligibleForRetry,
		&event.Time,
		&event.Metadata,
		&dataStr,
	)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scan failed: %w", err)
	}

	event.Data = []byte(dataStr)
	event.Time = event.Time.UTC()
	if event.MatchedDestinationIDs == nil {
		event.MatchedDestinationIDs = []string{}
	}
	return event, nil
}

func (s *logStore) RetrieveAttempt(ctx context.Context, req driver.RetrieveAttemptRequest) (*driver.AttemptRecord, error) {
	var conditions []string
	var args []any
	argNum := 1

	if req.TenantID != "" {
		conditions = append(conditions, fmt.Sprintf("tenant_id = $%d", argNum))
		args = append(args, req.TenantID)
		argNum++
	}

	conditions = append(conditions, fmt.Sprintf("id = $%d", argNum))
	args = append(args, req.AttemptID)

	whereClause := strings.Join(conditions, " AND ")

	query := fmt.Sprintf(`
		SELECT
			id,
			event_id,
			tenant_id,
			destination_id,
			destination_type,
			topic,
			status,
			time,
			attempt_number,
			manual,
			code,
			response_data,
			event_time,
			eligible_for_retry,
			event_data,
			event_metadata,
			latency_ms,
			message_id
		FROM attempts
		WHERE %s
		LIMIT 1`, whereClause)

	row := s.db.QueryRow(ctx, query, args...)

	var (
		id               string
		eventID          string
		tenantID         string
		destinationID    string
		destinationType  string
		topic            string
		status           string
		attemptTime      time.Time
		attemptNumber    int
		manual           bool
		code             string
		responseDataStr  string
		eventTime        time.Time
		eligibleForRetry bool
		eventData        string
		eventMetadata    map[string]string
		latencyMs        *int64
		messageID        string
	)

	err := row.Scan(
		&id,
		&eventID,
		&tenantID,
		&destinationID,
		&destinationType,
		&topic,
		&status,
		&attemptTime,
		&attemptNumber,
		&manual,
		&code,
		&responseDataStr,
		&eventTime,
		&eligibleForRetry,
		&eventData,
		&eventMetadata,
		&latencyMs,
		&messageID,
	)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scan failed: %w", err)
	}

	var responseData map[string]any
	if responseDataStr != "" {
		if err := json.Unmarshal([]byte(responseDataStr), &responseData); err != nil {
			return nil, fmt.Errorf("failed to unmarshal response_data: %w", err)
		}
	}

	// Normalize to UTC for consistent behavior across backends.
	attemptTime = attemptTime.UTC()
	eventTime = eventTime.UTC()

	return &driver.AttemptRecord{
		Attempt: &models.Attempt{
			ID:              id,
			TenantID:        tenantID,
			EventID:         eventID,
			DestinationID:   destinationID,
			DestinationType: destinationType,
			AttemptNumber:   attemptNumber,
			Manual:          manual,
			Status:          status,
			Time:            attemptTime,
			Code:            code,
			ResponseData:    responseData,
			LatencyMs:       latencyMs,
			MessageID:       messageID,
		},
		Event: &models.Event{
			ID:               eventID,
			TenantID:         tenantID,
			DestinationID:    destinationID,
			Topic:            topic,
			EligibleForRetry: eligibleForRetry,
			Time:             eventTime,
			Data:             []byte(eventData),
			Metadata:         eventMetadata,
		},
	}, nil
}

func (s *logStore) InsertMany(ctx context.Context, entries []*models.LogEntry) error {
	if len(entries) == 0 {
		return nil
	}

	// Collapse intra-batch duplicates: the attempts INSERT below uses
	// ON CONFLICT DO UPDATE, which Postgres rejects when the same (time, id)
	// appears twice in one statement (SQLSTATE 21000).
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
	events := make([]*models.Event, 0, len(eventMap))
	for _, e := range eventMap {
		events = append(events, e)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	// Insert events
	// Note: matched_destination_ids is passed as jsonb[] (each element is a JSON array)
	// and cast to text[] per row, because PostgreSQL's unnest flattens 2D text arrays.
	if len(events) > 0 {
		_, err = tx.Exec(ctx, `
			INSERT INTO events (id, tenant_id, matched_destination_ids, time, topic, eligible_for_retry, data, metadata)
			SELECT
				u.id, u.tenant_id,
				ARRAY(SELECT jsonb_array_elements_text(u.matched_dest_json)),
				u.time, u.topic, u.eligible_for_retry, u.data, u.metadata
			FROM unnest(
				$1::text[], $2::text[], $3::jsonb[],
				$4::timestamptz[], $5::text[], $6::boolean[], $7::text[], $8::jsonb[]
			) AS u(id, tenant_id, matched_dest_json, time, topic, eligible_for_retry, data, metadata)
			ON CONFLICT (time, id) DO NOTHING
		`, eventArrays(events)...)
		if err != nil {
			return fmt.Errorf("insert events failed: %w", err)
		}
	}

	// Insert attempts
	if len(entries) > 0 {
		_, err = tx.Exec(ctx, `
			INSERT INTO attempts (
				id, event_id, tenant_id, destination_id, destination_type, topic, status,
				time, attempt_number, manual, code, response_data,
				event_time, eligible_for_retry, event_data, event_metadata,
				latency_ms, message_id
			)
			SELECT * FROM unnest(
				$1::text[], $2::text[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[],
				$8::timestamptz[], $9::integer[], $10::boolean[], $11::text[], $12::text[],
				$13::timestamptz[], $14::boolean[], $15::text[], $16::jsonb[],
				$17::integer[], $18::text[]
			)
			ON CONFLICT (time, id) DO UPDATE SET
				status = EXCLUDED.status,
				code = EXCLUDED.code,
				response_data = EXCLUDED.response_data,
				latency_ms = EXCLUDED.latency_ms
		`, attemptArrays(entries)...)
		if err != nil {
			return fmt.Errorf("insert attempts failed: %w", err)
		}
	}

	return tx.Commit(ctx)
}

func eventArrays(events []*models.Event) []any {
	ids := make([]string, len(events))
	tenantIDs := make([]string, len(events))
	matchedDestJSON := make([]string, len(events))
	times := make([]time.Time, len(events))
	topics := make([]string, len(events))
	eligibleForRetries := make([]bool, len(events))
	datas := make([]string, len(events))
	metadatas := make([]map[string]string, len(events))

	for i, e := range events {
		ids[i] = e.ID
		tenantIDs[i] = e.TenantID
		matched := e.MatchedDestinationIDs
		if matched == nil {
			matched = []string{}
		}
		b, _ := json.Marshal(matched)
		matchedDestJSON[i] = string(b)
		times[i] = e.Time
		topics[i] = e.Topic
		eligibleForRetries[i] = e.EligibleForRetry
		datas[i] = string(e.Data)
		// metadata is jsonb NOT NULL; a nil map encodes to SQL NULL under
		// pgx and is rejected. Persist an empty object instead.
		metadata := e.Metadata
		if metadata == nil {
			metadata = map[string]string{}
		}
		metadatas[i] = metadata
	}

	return []any{
		ids,
		tenantIDs,
		matchedDestJSON,
		times,
		topics,
		eligibleForRetries,
		datas,
		metadatas,
	}
}

// attemptArrays extracts arrays from log entries for bulk insert.
func attemptArrays(entries []*models.LogEntry) []any {
	n := len(entries)

	ids := make([]string, n)
	eventIDs := make([]string, n)
	tenantIDs := make([]string, n)
	destinationIDs := make([]string, n)
	destinationTypes := make([]string, n)
	topics := make([]string, n)
	statuses := make([]string, n)
	times := make([]time.Time, n)
	attemptNumbers := make([]int, n)
	manuals := make([]bool, n)
	codes := make([]string, n)
	responseDatas := make([]string, n)
	eventTimes := make([]time.Time, n)
	eligibleForRetries := make([]bool, n)
	eventDatas := make([]string, n)
	eventMetadatas := make([]map[string]string, n)
	latencies := make([]*int64, n)
	messageIDs := make([]string, n)

	for i, entry := range entries {
		a := entry.Attempt
		e := entry.Event

		ids[i] = a.ID
		eventIDs[i] = a.EventID
		tenantIDs[i] = e.TenantID
		destinationIDs[i] = a.DestinationID
		destinationTypes[i] = a.DestinationType
		topics[i] = e.Topic
		statuses[i] = a.Status
		times[i] = a.Time
		attemptNumbers[i] = a.AttemptNumber
		manuals[i] = a.Manual
		codes[i] = a.Code
		responseDataJSON, _ := json.Marshal(a.ResponseData)
		responseDatas[i] = string(responseDataJSON)
		eventTimes[i] = e.Time
		eligibleForRetries[i] = e.EligibleForRetry
		eventDatas[i] = string(e.Data)
		// event_metadata is jsonb NOT NULL; see eventArrays.
		eventMetadata := e.Metadata
		if eventMetadata == nil {
			eventMetadata = map[string]string{}
		}
		eventMetadatas[i] = eventMetadata
		latencies[i] = a.LatencyMs
		messageIDs[i] = a.MessageID
	}

	return []any{
		ids,
		eventIDs,
		tenantIDs,
		destinationIDs,
		destinationTypes,
		topics,
		statuses,
		times,
		attemptNumbers,
		manuals,
		codes,
		responseDatas,
		eventTimes,
		eligibleForRetries,
		eventDatas,
		eventMetadatas,
		latencies,
		messageIDs,
	}
}

// matchAny filters column on one or more values. A single value is compared
// with "=" rather than "= ANY(array)": the planner cannot take index order from
// an array comparison, so ORDER BY time DESC LIMIT n over "tenant_id = ANY($1)
// AND destination_id = ANY($2)" walks the primary key newest-first and filters
// every newer row, while "tenant_id = $1 AND destination_id = $2" reads the
// first n entries of idx_attempts_tenant_dest_time. With 1.5M attempts and a
// destination whose latest attempt is old, that is seconds against microseconds.
func matchAny(column string, values []string, argNum int) (string, any) {
	if len(values) == 1 {
		return fmt.Sprintf("%s = $%d", column, argNum), values[0]
	}
	return fmt.Sprintf("%s = ANY($%d)", column, argNum), values
}
