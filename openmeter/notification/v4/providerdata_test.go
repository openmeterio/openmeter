package v4

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProviderDataCollection(t *testing.T) {
	type test struct {
		name string
		data map[string]string
		want ProviderDataCollection
	}

	cases := []test{
		{
			name: "ReplaceOnlyOwner",
			data: map[string]string{"id": "new"},
			want: ProviderDataCollection{
				"svix":  {"id": "new"},
				"other": {"id": "keep"},
			},
		},
		{
			name: "NilClearsOwner",
			data: nil,
			want: ProviderDataCollection{"other": {"id": "keep"}},
		},
		{
			name: "EmptyClearsOwner",
			data: map[string]string{},
			want: ProviderDataCollection{"other": {"id": "keep"}},
		},
		{
			name: "ProviderCannotChooseOwner",
			data: map[string]string{"other.id": "local-key"},
			want: ProviderDataCollection{
				"svix":  {"other.id": "local-key"},
				"other": {"id": "keep"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			original := ProviderDataCollection{
				"svix":  {"id": "old", "stale": "remove"},
				"other": {"id": "keep"},
			}
			before := original.Clone()

			result := original.WithProviderData("SvIx", tc.data)
			require.Equal(t, tc.want, result)
			require.Equal(t, before, original)

			result["other"]["id"] = "mutated"
			require.Equal(t, "keep", original["other"]["id"])

			if len(tc.data) != 0 {
				result["svix"]["extra"] = "mutated"
				require.NotContains(t, tc.data, "extra")
			}
		})
	}

	t.Run("ExtractedSnapshotIsIndependent", func(t *testing.T) {
		original := ProviderDataCollection{
			"svix":  {"id": "old"},
			"other": {"id": "keep"},
		}
		name := ProviderName("SVIX")
		data := original.ForProvider(name)
		require.Equal(t, map[string]string{"id": "old"}, data)
		require.Nil(t, original.ForProvider("missing"))

		data["id"] = "mutated"
		require.Equal(t, "old", original["svix"]["id"])
	})

	t.Run("NilCollection", func(t *testing.T) {
		var original ProviderDataCollection
		require.Nil(t, original.Clone())
		require.Nil(t, original.ForProvider("svix"))

		result := original.WithProviderData("svix", map[string]string{"id": "new"})
		require.Equal(t, "new", result["svix"]["id"])
		require.Nil(t, original)
	})

	t.Run("NestedJSON", func(t *testing.T) {
		original := ProviderDataCollection{"svix": {"id": "remote"}}
		encoded, err := json.Marshal(original)
		require.NoError(t, err)
		require.JSONEq(t, `{"svix":{"id":"remote"}}`, string(encoded))

		var decoded ProviderDataCollection
		require.NoError(t, json.Unmarshal(encoded, &decoded))
		require.Equal(t, original, decoded)

		require.Error(t, json.Unmarshal([]byte(`{"svix.id":"legacy"}`), &decoded))
	})
}

func TestProviderNameValidate(t *testing.T) {
	type test struct {
		name  string
		value ProviderName
		valid bool
	}

	cases := []test{
		{
			name:  "Svix",
			value: "svix",
			valid: true,
		},
		{
			name:  "Noop",
			value: "noop",
			valid: true,
		},
		{
			name:  "Empty",
			value: "",
		},
		{
			name:  "Blank",
			value: "  ",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.value.Validate()
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestProviderNameString(t *testing.T) {
	type test struct {
		name  string
		input ProviderName
		want  string
	}

	cases := []test{
		{
			name:  "Lowercase",
			input: "svix",
			want:  "svix",
		},
		{
			name:  "Uppercase",
			input: "SVIX",
			want:  "svix",
		},
		{
			name:  "MixedCase",
			input: "MyProvider",
			want:  "myprovider",
		},
		{
			name:  "Empty",
			input: "",
			want:  "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.input.String())
		})
	}
}
