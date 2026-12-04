package meter

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRewriteBracketMembers(t *testing.T) {
	tests := []struct {
		path string
		want string
	}{
		{path: `$['transaction-count']`, want: `$."transaction-count"`},
		{path: `$["billing-info"]['region-code']`, want: `$."billing-info"."region-code"`},
		{path: `$.account["plan.tier"]`, want: `$.account."plan.tier"`},
		{path: `$['items'][0]`, want: `$."items"[0]`},
		// Brackets inside an already quoted name are part of the literal key.
		{path: `$."a['b']"`, want: `$."a['b']"`},
		// The library would strip the leading dot and read another key.
		{path: `$['.transaction-count']`, want: `$['.transaction-count']`},
		{path: `$['length()']`, want: `$."length()"`},
		{path: `$.items[*].price`, want: `$.items[*].price`},
		{path: `$.items[?(@.name == "x")]`, want: `$.items[?(@.name == "x")]`},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			assert.Equal(t, tt.want, rewriteBracketMembers(tt.path))
		})
	}
}
