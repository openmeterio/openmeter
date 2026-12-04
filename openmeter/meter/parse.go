package meter

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/oliveagle/jsonpath"
	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/pkg/models"
)

var _ models.GenericError = (*ErrInvalidEvent)(nil)

type ErrInvalidEvent struct {
	err error
}

func (e ErrInvalidEvent) Error() string {
	s := "invalid event"
	if e.err != nil {
		return s + ": " + e.err.Error()
	}

	return s
}

func (e ErrInvalidEvent) Unwrap() error {
	return e.err
}

func NewErrInvalidEvent(err error) error {
	return ErrInvalidEvent{err: err}
}

var _ models.GenericError = (*ErrInvalidMeter)(nil)

type ErrInvalidMeter struct {
	err error
}

func (e ErrInvalidMeter) Error() string {
	s := "invalid meter"
	if e.err != nil {
		return s + ": " + e.err.Error()
	}

	return s
}

func (e ErrInvalidMeter) Unwrap() error {
	return e.err
}

func NewErrInvalidMeter(err error) error {
	return &ErrInvalidMeter{err: err}
}

type ParsedEvent struct {
	Value       *float64
	ValueString *string
	GroupBy     map[string]string
}

func ParseEventString(meter Meter, data string) (*ParsedEvent, error) {
	return ParseEvent(meter, []byte(data))
}

// ParseEvent validates and parses an event against a meter.
func ParseEvent(meter Meter, data []byte) (*ParsedEvent, error) {
	// Parse CloudEvents data
	var (
		event interface{}
		err   error
	)

	parsedEvent := &ParsedEvent{
		GroupBy: map[string]string{},
	}

	if len(data) > 0 {
		err = json.Unmarshal(data, &event)
		if err != nil {
			return parsedEvent, NewErrInvalidEvent(fmt.Errorf("failed to parse event data: %w", err))
		}
	}

	// Parse group by fields
	parsedEvent.GroupBy = parseGroupBy(meter, event)

	// We can skip count events as they don't have value property
	if meter.Aggregation == MeterAggregationCount {
		parsedEvent.Value = lo.ToPtr(1.0)

		return parsedEvent, nil
	}

	// Non count events require value property to be present
	// If the event data is null, we return an error as value property is missing
	if event == nil {
		return parsedEvent, NewErrInvalidEvent(errors.New("null and missing value property"))
	}

	if meter.ValueProperty == nil {
		return parsedEvent, NewErrInvalidEvent(errors.New("non count meter value property is missing"))
	}

	// Get value from event data by value property
	var rawValue interface{}

	rawValue, err = lookupJSONPath(event, *meter.ValueProperty)
	if err != nil {
		return parsedEvent, NewErrInvalidEvent(fmt.Errorf("missing value property: %q", *meter.ValueProperty))
	}

	if rawValue == nil {
		return parsedEvent, NewErrInvalidEvent(errors.New("value cannot be null"))
	}

	// Aggregation specific value validation
	switch meter.Aggregation {
	// UNIQUE_COUNT aggregation requires string property value
	case MeterAggregationUniqueCount:
		// We convert the value to string
		parsedEvent.ValueString = lo.ToPtr(fmt.Sprintf("%v", rawValue))

		return parsedEvent, nil
	// SUM, AVG, MIN, MAX, LATEST aggregations require float64 parsable value property value
	case MeterAggregationSum, MeterAggregationAvg, MeterAggregationMin, MeterAggregationMax, MeterAggregationLatest:
		switch v := rawValue.(type) {
		case string:
			parsedValue, err := strconv.ParseFloat(v, 64)
			if err != nil {
				// TODO: omit value or make sure it's length is not too long
				return parsedEvent, NewErrInvalidEvent(fmt.Errorf("value cannot be parsed as float64: %s", v))
			}

			if err := validateFloat64(parsedValue); err != nil {
				return parsedEvent, NewErrInvalidEvent(err)
			}

			parsedEvent.Value = lo.ToPtr(parsedValue)

			return parsedEvent, nil
		case float64:
			if err := validateFloat64(v); err != nil {
				return parsedEvent, NewErrInvalidEvent(err)
			}

			parsedEvent.Value = lo.ToPtr(v)

			return parsedEvent, nil
		default:
			return parsedEvent, NewErrInvalidEvent(fmt.Errorf("unsupported value property type: %T", v))
		}
	}

	return parsedEvent, NewErrInvalidMeter(fmt.Errorf("unknown meter aggregation: %s", meter.Aggregation))
}

// valiodateFloat64 validates a float64 value
func validateFloat64(v float64) error {
	if math.IsNaN(v) {
		return errors.New("value cannot be NaN")
	}

	if math.IsInf(v, 0) {
		return errors.New("value cannot be infinity")
	}

	return nil
}

// parseGroupBy parses the group by fields from the event data
// we allow the group by fields to be missing in the event data or the data to be null
// in such cases we set the group by value to empty string
func parseGroupBy(meter Meter, data interface{}) map[string]string {
	groupBy := map[string]string{}

	// Group by fields
	for groupByKey, groupByPath := range meter.GroupBy {
		var groupByValue string

		rawGroupBy, err := lookupJSONPath(data, groupByPath)
		if err != nil {
			groupByValue = ""
		} else {
			groupByValue = fmt.Sprintf("%v", rawGroupBy)
		}

		groupBy[groupByKey] = groupByValue
	}

	return groupBy
}

// Matches a bracketed, quoted member name such as ['transaction-count'] or
// ["transaction-count"] at the start of the input. Names containing quotes,
// brackets or backslashes are left alone because the quoted dot form can't
// express them.
var bracketMemberRegExp = regexp.MustCompile(`^\[\s*(?:'([^'"\[\]\\]+)'|"([^'"\[\]\\]+)")\s*\]`)

// lookupJSONPath reads a meter JSONPath from event data the same way ClickHouse
// does when it aggregates usage. ClickHouse accepts bracket notation like
// $['transaction-count'], but the jsonpath library treats anything in brackets
// as an array index. Without the rewrite the events page flags valid events as
// missing their value property even though the meter counts them.
func lookupJSONPath(data interface{}, path string) (interface{}, error) {
	return jsonpath.JsonPathLookup(data, rewriteBracketMembers(path))
}

// rewriteBracketMembers turns ['name'] and ["name"] into the library's quoted
// dot form ."name". Text already inside double quotes is copied as is, because
// it's part of a literal member name. Names starting with a dot are left in
// bracket form: the library strips that dot and would read a different key, so
// failing the lookup is safer than returning the wrong value.
func rewriteBracketMembers(path string) string {
	var b strings.Builder

	inQuotes := false

	for i := 0; i < len(path); {
		c := path[i]

		if c == '"' {
			inQuotes = !inQuotes
		}

		if !inQuotes && c == '[' {
			if m := bracketMemberRegExp.FindStringSubmatch(path[i:]); m != nil {
				name := m[1] + m[2]
				if !strings.HasPrefix(name, ".") {
					b.WriteString(`."` + name + `"`)
					i += len(m[0])

					continue
				}
			}
		}

		b.WriteByte(c)
		i++
	}

	return b.String()
}
