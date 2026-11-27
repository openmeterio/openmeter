package jsonx

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestObject(t *testing.T) {
	for name, tc := range map[string]struct {
		raw     string
		want    map[string]any
		wantErr bool
	}{
		"empty is absent":         {raw: ""},
		"whitespace is absent":    {raw: " \n"},
		"null is absent":          {raw: "null"},
		"empty object is present": {raw: "{}", want: map[string]any{}},
		"object":                  {raw: `{"a":{"b":[1,"x"]}}`, want: map[string]any{"a": map[string]any{"b": []any{json.Number("1"), "x"}}}},
		"numbers keep their text": {raw: `{"n":12345678901234567890}`, want: map[string]any{"n": json.Number("12345678901234567890")}},
		"array is not an object":  {raw: `[]`, wantErr: true},
		"string is not an object": {raw: `"x"`, wantErr: true},
		"number is not an object": {raw: `1`, wantErr: true},
		"invalid JSON":            {raw: `{"a":`, wantErr: true},
		"trailing data":           {raw: `{} {}`, wantErr: true},
		"null with trailing data": {raw: `null {}`, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Object([]byte(tc.raw))

			if tc.wantErr {
				require.Error(t, err)
				assert.Nil(t, got)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
