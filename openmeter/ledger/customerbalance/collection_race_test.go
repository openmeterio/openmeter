package customerbalance

import (
	"context"
	"testing"

	"github.com/alpacahq/alpacadecimal"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/pagination"
)

type collectAfterListing struct {
	chargesService
	collect func()
}

func (s *collectAfterListing) ListCharges(ctx context.Context, input charges.ListChargesInput) (pagination.Result[charges.Charge], error) {
	result, err := s.chargesService.ListCharges(ctx, input)
	if err == nil && len(result.Items) > 0 && result.Items[0].Type() == meta.ChargeTypeFlatFee && s.collect != nil {
		s.collect()
		s.collect = nil
	}

	return result, err
}

func TestGetBalancesCollectionBetweenChargeAndLedgerReads(t *testing.T) {
	// Given 100 funded credits and 30 still outstanding on a charge.
	env := newTestEnv(t)
	env.bookFBOBalance(t, alpacadecimal.NewFromInt(100))
	env.fundOpenReceivable(t, alpacadecimal.NewFromInt(100))
	charge := env.createFlatFeeCharge(t, alpacadecimal.NewFromInt(30), productcatalog.CreditOnlySettlementMode, env.sp())

	// Commit collection on another connection as soon as the reader sees the open charge.
	store := &collectAfterListing{
		chargesService: env.Service.ChargesService,
		collect:        func() { env.advanceFlatFeeCharge(t, charge) },
	}
	env.Service.ChargesService = store
	facade, err := NewFacade(env.Service)
	require.NoError(t, err)

	request := GetBalancesInput{CustomerID: env.CustomerID}
	first, err := facade.GetBalances(t.Context(), request)
	require.NoError(t, err)
	require.Nil(t, store.collect)
	require.Len(t, first, 1)
	require.Equal(t, float64(70), first[0].Balance.Live().InexactFloat64())
	require.Equal(t, float64(100), first[0].Balance.Booked().InexactFloat64())

	// The next read sees the debit and the matching realization together.
	next, err := facade.GetBalances(t.Context(), request)
	require.NoError(t, err)
	require.Len(t, next, 1)
	require.Equal(t, float64(70), next[0].Balance.Booked().InexactFloat64())
	require.Equal(t, float64(70), next[0].Balance.Live().InexactFloat64())
}
