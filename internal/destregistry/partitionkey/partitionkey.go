package partitionkey

import (
	"errors"
	"fmt"

	"github.com/hookdeck/outpost/internal/destregistry"
	"github.com/hookdeck/outpost/internal/destregistry/safejmespath"
)

// Template is a partition key template, compiled once.
type Template struct {
	compiled *safejmespath.Template
}

// Validate checks a template on create and update: it must parse and be one
// of the accepted forms. An empty template is valid.
func Validate(template string) error {
	if template == "" {
		return nil
	}
	if err := safejmespath.Check(template); err != nil {
		return patternError()
	}
	return nil
}

// New compiles the template of a stored destination. A template that does not
// parse is not an error: it yields the fallback key, as it always has. A
// template that parses but is not an accepted form is an error and is never
// evaluated.
func New(template string) (*Template, error) {
	return newTemplate(template, "data")
}

// NewDataOnly is New for a template whose input is the event data itself, so
// its paths start at the data's top-level fields.
func NewDataOnly(template string) (*Template, error) {
	return newTemplate(template, "")
}

func newTemplate(template, dataKey string) (*Template, error) {
	if template == "" {
		return &Template{}, nil
	}
	compiled, err := safejmespath.Compile(template, dataKey)
	if errors.Is(err, safejmespath.ErrNotAccepted) {
		return nil, patternError()
	}
	if err != nil {
		return &Template{}, nil
	}
	return &Template{compiled: compiled}, nil
}

func patternError() error {
	return destregistry.NewErrDestinationValidation([]destregistry.ValidationErrorDetail{
		{Field: "config.partition_key_template", Type: "pattern"},
	})
}

// ReadsData reports whether the template reads the event data, so callers can
// skip parsing it when it does not.
func (t *Template) ReadsData() bool {
	return t != nil && t.compiled != nil && t.compiled.ReadsData
}

// ParseData decodes the event data for Evaluate, only as far as the template
// reads it. Call it only when ReadsData is true.
func (t *Template) ParseData(data []byte) (map[string]interface{}, error) {
	return t.compiled.ParseData(data)
}

// Evaluate extracts a partition key from payload.
// If there is no template or evaluation returns nil/empty, fallbackKey is returned.
func (t *Template) Evaluate(payload map[string]interface{}, fallbackKey string) (string, error) {
	if t == nil || t.compiled == nil {
		return fallbackKey, nil
	}

	result, err := t.compiled.Search(payload)
	if err != nil {
		return "", fmt.Errorf("error evaluating partition key template: %w", err)
	}

	if result == nil {
		return fallbackKey, nil
	}

	switch v := result.(type) {
	case string:
		if v == "" {
			return fallbackKey, nil
		}
		return v, nil
	case float64:
		return fmt.Sprintf("%g", v), nil
	case int:
		return fmt.Sprintf("%d", v), nil
	case bool:
		return fmt.Sprintf("%t", v), nil
	default:
		return fmt.Sprintf("%v", v), nil
	}
}
