package partitionkey_test

import (
	"encoding/json"
	"testing"

	"github.com/hookdeck/outpost/internal/destregistry/partitionkey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEvaluate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		template    string
		payload     map[string]interface{}
		fallbackKey string
		expected    string
	}{
		{
			name:        "empty template returns fallback",
			template:    "",
			payload:     map[string]interface{}{"key": "value"},
			fallbackKey: "fallback-123",
			expected:    "fallback-123",
		},
		{
			name:     "simple field access",
			template: "metadata.topic",
			payload: map[string]interface{}{
				"metadata": map[string]interface{}{"topic": "test-topic"},
			},
			fallbackKey: "fallback",
			expected:    "test-topic",
		},
		{
			name:     "nested field access",
			template: "data.user.id",
			payload: map[string]interface{}{
				"data": map[string]interface{}{
					"user": map[string]interface{}{"id": "user-456"},
				},
			},
			fallbackKey: "fallback",
			expected:    "user-456",
		},
		{
			name:     "join expression",
			template: "join('-', [metadata.topic, metadata.\"event-id\"])",
			payload: map[string]interface{}{
				"metadata": map[string]interface{}{
					"topic":    "test-topic",
					"event-id": "event-123",
				},
			},
			fallbackKey: "fallback",
			expected:    "test-topic-event-123",
		},
		{
			name:     "non-existent field returns fallback",
			template: "metadata.nonexistent",
			payload: map[string]interface{}{
				"metadata": map[string]interface{}{"topic": "test"},
			},
			fallbackKey: "fallback-123",
			expected:    "fallback-123",
		},
		{
			name:        "template that does not parse returns the fallback",
			template:    "metadata.topic[",
			payload:     map[string]interface{}{},
			fallbackKey: "fallback",
			expected:    "fallback",
		},
		{
			name:     "numeric value",
			template: "data.count",
			payload: map[string]interface{}{
				"data": map[string]interface{}{"count": float64(123)},
			},
			fallbackKey: "fallback",
			expected:    "123",
		},
		{
			name:     "boolean value",
			template: "data.active",
			payload: map[string]interface{}{
				"data": map[string]interface{}{"active": true},
			},
			fallbackKey: "fallback",
			expected:    "true",
		},
		{
			name:     "empty string result returns fallback",
			template: "data.empty",
			payload: map[string]interface{}{
				"data": map[string]interface{}{"empty": ""},
			},
			fallbackKey: "fallback-123",
			expected:    "fallback-123",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			template, err := partitionkey.New(tt.template)
			require.NoError(t, err)
			result, err := template.Evaluate(tt.payload, tt.fallbackKey)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestNew_Validate(t *testing.T) {
	t.Parallel()

	assert.NoError(t, partitionkey.Validate(""))
	assert.NoError(t, partitionkey.Validate(`not_null(data.a, 'x')`))
	for _, template := range []string{`map(&a, data.b)`, `data[*].a`, `data.`} {
		assert.Error(t, partitionkey.Validate(template), template)
	}

	// Stored: a template that does not parse falls back, one outside the
	// accepted forms is refused.
	_, err := partitionkey.New(`data.`)
	assert.NoError(t, err)
	_, err = partitionkey.New(`map(&a, data.b)`)
	assert.Error(t, err)
}

// Numbers come out of the event JSON as float64. They must be written in plain
// decimal, as they appear in the event, not in exponent notation.
func TestEvaluate_NumberKeys(t *testing.T) {
	t.Parallel()

	template, err := partitionkey.New("data.id")
	require.NoError(t, err)

	for _, number := range []string{"123", "1234567", "-9876543210", "12.5"} {
		var payload map[string]interface{}
		require.NoError(t, json.Unmarshal([]byte(`{"data":{"id":`+number+`}}`), &payload))

		key, err := template.Evaluate(payload, "fallback")
		require.NoError(t, err)
		assert.Equal(t, number, key)
	}
}

func TestTemplate_ReadsData(t *testing.T) {
	t.Parallel()

	var none *partitionkey.Template
	assert.False(t, none.ReadsData())
	for template, want := range map[string]bool{
		"":               false,
		`data.`:          false,
		`metadata.topic`: false,
		`data.id`:        true,
	} {
		compiled, err := partitionkey.New(template)
		require.NoError(t, err)
		assert.Equal(t, want, compiled.ReadsData(), template)
	}

	// With the data as the input, a path reads it whatever its name.
	for template, want := range map[string]bool{
		"":   false,
		`id`: true,
	} {
		compiled, err := partitionkey.NewDataOnly(template)
		require.NoError(t, err)
		assert.Equal(t, want, compiled.ReadsData(), template)
	}
}
