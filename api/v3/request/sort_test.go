package request

import (
	"net/http"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/api/v3/apierrors"
)

func TestParseSortOrder(t *testing.T) {
	for name, tc := range map[string]struct {
		sort       *string
		want       SortOrder
		wantErr    bool
		wantReason string
	}{
		"missing sort selects the default": {sort: nil, want: SortOrderDesc},
		"field only is ascending":          {sort: lo.ToPtr("created_at"), want: SortOrderAsc},
		"asc":                              {sort: lo.ToPtr("created_at asc"), want: SortOrderAsc},
		"desc":                             {sort: lo.ToPtr("created_at desc"), want: SortOrderDesc},
		"unsupported field":                {sort: lo.ToPtr("name"), wantErr: true, wantReason: `unsupported sort field "name", supported fields: created_at`},
		"unsupported field with order":     {sort: lo.ToPtr("name desc"), wantErr: true, wantReason: `unsupported sort field "name", supported fields: created_at`},
		"invalid order":                    {sort: lo.ToPtr("created_at sideways"), wantErr: true},
		"too many parts":                   {sort: lo.ToPtr("created_at asc extra"), wantErr: true},
		"empty":                            {sort: lo.ToPtr(""), wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ParseSortOrder(t.Context(), tc.sort, "created_at", SortOrderDesc)

			if tc.wantErr {
				require.Error(t, err)

				var badRequest *apierrors.BaseAPIError
				require.ErrorAs(t, err, &badRequest)
				assert.Equal(t, http.StatusBadRequest, badRequest.Status)

				if tc.wantReason != "" {
					require.Len(t, badRequest.InvalidParameters, 1)
					assert.Equal(t, "sort", badRequest.InvalidParameters[0].Field)
					assert.Equal(t, tc.wantReason, badRequest.InvalidParameters[0].Reason)
				}

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
