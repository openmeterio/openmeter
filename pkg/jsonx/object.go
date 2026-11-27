package jsonx

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Object decodes a JSON document that must be an object.
//
// Empty input and JSON null mean the object is absent: it returns a nil map and
// no error, and the caller decides what absent means (a required object is
// usually {}, an optional one is omitted). Anything else that is not a JSON
// object, including an array, a scalar, or trailing data, is an error. Numbers
// stay json.Number, because float64 would change large or precise values.
func Object(raw []byte) (map[string]any, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("not a JSON object: %w", err)
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("not a JSON object: unexpected data after the document")
	}

	return out, nil
}
