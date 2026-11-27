package channels

import (
	"context"
	"net/http"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/api/v3/apierrors"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/framework/transport/httptransport/encoder"
)

// errorEncoder renders a replace of a deleted Channel as 410 Gone;
// apierrors.GenericErrorEncoder does not recognize it.
func errorEncoder() encoder.ErrorEncoder {
	return func(ctx context.Context, err error, w http.ResponseWriter, r *http.Request) bool {
		if _, ok := lo.ErrorsAs[*v4.ChannelDeletedError](err); !ok {
			return false
		}

		apierrors.NewGoneError(ctx, err).HandleAPIError(w, r)

		return true
	}
}
