package adapter

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/ent/db"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	taxcodetestutils "github.com/openmeterio/openmeter/openmeter/taxcode/testutils"
	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/datetime"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/pagination"
	"github.com/openmeterio/openmeter/pkg/sortx"
)

func TestListCustomersToAdvance(t *testing.T) {
	suite.Run(t, new(ListCustomersToAdvanceSuite))
}

type ListCustomersToAdvanceSuite struct {
	suite.Suite

	testDB   *testutils.TestDB
	dbClient *db.Client
	adapter  charges.ChargesSearchAdapter

	taxCodeEnv           *taxcodetestutils.TestEnv
	taxCodeIDByNamespace map[string]string
}

func (s *ListCustomersToAdvanceSuite) SetupSuite() {
	t := s.T()

	s.testDB = testutils.InitPostgresDB(t, testutils.PostgresDBStateAtlasMigrated)
	s.dbClient = db.NewClient(db.Driver(s.testDB.EntDriver.Driver()))

	a, err := New(Config{
		Client: s.dbClient,
		Logger: slog.Default(),
	})
	require.NoError(t, err)
	s.adapter = a

	s.taxCodeEnv = taxcodetestutils.NewTestEnvFromClient(t, s.dbClient, slog.Default())
	s.taxCodeIDByNamespace = make(map[string]string)
}

func (s *ListCustomersToAdvanceSuite) TearDownSuite() {
	s.testDB.EntDriver.Close()
	s.testDB.PGDriver.Close()
}

// createCustomer creates a customer record and returns its generated ID.
func (s *ListCustomersToAdvanceSuite) createCustomer(namespace string) string {
	s.T().Helper()

	c, err := s.dbClient.Customer.Create().
		SetNamespace(namespace).
		SetName("test-customer").
		Save(s.T().Context())
	s.Require().NoError(err)

	return c.ID
}

// insertFlatFeeCharge inserts a minimal flat fee charge row for testing the search view.
func (s *ListCustomersToAdvanceSuite) insertFlatFeeCharge(namespace, customerID string, status meta.ChargeStatus, advanceAfter *time.Time) string {
	s.T().Helper()

	charge, err := s.newFlatFeeCharge(namespace, customerID, status).
		SetNillableAdvanceAfter(advanceAfter).
		Save(s.T().Context())
	s.Require().NoError(err)

	return charge.ID
}

func (s *ListCustomersToAdvanceSuite) newFlatFeeCharge(namespace, customerID string, status meta.ChargeStatus) *db.ChargeFlatFeeCreate {
	s.T().Helper()

	now := time.Now().UTC().Truncate(time.Microsecond)
	taxCodeID, ok := s.taxCodeIDByNamespace[namespace]
	if !ok {
		taxCodeID = s.taxCodeEnv.CreateTaxCode(s.T(), namespace).ID
		s.taxCodeIDByNamespace[namespace] = taxCodeID
	}

	return s.dbClient.ChargeFlatFee.Create().
		SetNamespace(namespace).
		SetCustomerID(customerID).
		SetStatus(status).
		SetStatusDetailed(flatfee.Status(status)).
		SetFiatCurrencyCode(currencyx.Code("USD")).
		SetManagedBy(billing.SubscriptionManagedLine).
		SetName("test-charge").
		SetPaymentTerm(productcatalog.InArrearsPaymentTerm).
		SetInvoiceAt(now).
		SetSettlementMode(productcatalog.CreditOnlySettlementMode).
		SetTaxCodeID(taxCodeID).
		SetProRating(flatfee.NoProratingAdapterMode).
		SetAmountBeforeProration(alpacadecimal.NewFromInt(100)).
		SetAmountAfterProration(alpacadecimal.NewFromInt(100)).
		SetServicePeriodFrom(now).
		SetServicePeriodTo(now.Add(time.Hour)).
		SetBillingPeriodFrom(now).
		SetBillingPeriodTo(now.Add(time.Hour)).
		SetFullServicePeriodFrom(now).
		SetFullServicePeriodTo(now.Add(time.Hour))
}

func (s *ListCustomersToAdvanceSuite) TestListChargesDeletedAtFilter() {
	ctx := s.T().Context()
	ns := "test-list-charges-deleted-at-filter"
	now := time.Now().UTC().Truncate(time.Microsecond)
	deletedAt := now.Add(time.Minute)

	customerID := s.createCustomer(ns)

	liveChargeID := s.insertFlatFeeCharge(ns, customerID, meta.ChargeStatusActive, nil)
	overrideDeletedChargeID := s.insertFlatFeeCharge(ns, customerID, meta.ChargeStatusActive, nil)
	baseDeletedChargeID := s.insertFlatFeeCharge(ns, customerID, meta.ChargeStatusActive, nil)

	_, err := s.dbClient.ChargeFlatFee.UpdateOneID(overrideDeletedChargeID).
		SetDeletedAt(deletedAt).
		Save(ctx)
	s.Require().NoError(err)

	_, err = s.dbClient.ChargeFlatFee.UpdateOneID(baseDeletedChargeID).
		SetDeletedAt(deletedAt).
		SetIntentDeletedAt(deletedAt).
		Save(ctx)
	s.Require().NoError(err)

	listIDs := func(input charges.ListChargesInput) []string {
		s.T().Helper()

		input.Namespace = ns
		input.ChargeTypes = []meta.ChargeType{meta.ChargeTypeFlatFee}

		result, err := s.adapter.ListCharges(ctx, input)
		s.Require().NoError(err)

		out := make([]string, 0, len(result.Items))
		for _, item := range result.Items {
			out = append(out, item.ID.ID)
		}

		return out
	}

	s.ElementsMatch([]string{liveChargeID}, listIDs(charges.ListChargesInput{}))
	s.ElementsMatch([]string{liveChargeID}, listIDs(charges.ListChargesInput{
		DeletedAtFilter: charges.ListChargesDeletedAtFilterEffective,
	}))
	s.ElementsMatch([]string{liveChargeID, overrideDeletedChargeID}, listIDs(charges.ListChargesInput{
		DeletedAtFilter: charges.ListChargesDeletedAtFilterBaseIntent,
	}))
	s.ElementsMatch([]string{liveChargeID, overrideDeletedChargeID, baseDeletedChargeID}, listIDs(charges.ListChargesInput{
		IncludeDeleted: true,
	}))
}

func (s *ListCustomersToAdvanceSuite) TestListChargesPagination() {
	ctx := s.T().Context()
	ns := "test-list-charges-pagination"
	customerID := s.createCustomer(ns)

	// Given live charges and an unrelated namespace with its own charge.
	ids := []string{
		s.insertFlatFeeCharge(ns, customerID, meta.ChargeStatusActive, nil),
		s.insertFlatFeeCharge(ns, customerID, meta.ChargeStatusActive, nil),
		s.insertFlatFeeCharge(ns, customerID, meta.ChargeStatusActive, nil),
	}
	sort.Strings(ids)
	otherNS := ns + "-other"
	s.insertFlatFeeCharge(otherNS, s.createCustomer(otherNS), meta.ChargeStatusActive, nil)

	var queries []string
	client := db.NewClient(db.Driver(s.testDB.EntDriver.Driver()), db.Debug(), db.Log(func(args ...any) {
		message := fmt.Sprint(args...)
		if strings.Contains(message, "SELECT") {
			queries = append(queries, message)
		}
	}))
	searchAdapter, err := New(Config{Client: client, Logger: slog.Default()})
	s.Require().NoError(err)

	for _, tc := range []struct {
		name       string
		page       pagination.Page
		order      sortx.Order
		expected   []string
		queryCount int
	}{
		{name: "all", expected: ids, queryCount: 1},
		{name: "all descending", order: sortx.OrderDesc, expected: []string{ids[2], ids[1], ids[0]}, queryCount: 1},
		{name: "first page", page: pagination.NewPage(1, 2), expected: ids[:2], queryCount: 2},
		{name: "last page", page: pagination.NewPage(2, 2), expected: ids[2:], queryCount: 2},
		{name: "past last page", page: pagination.NewPage(3, 2), expected: []string{}, queryCount: 2},
	} {
		s.Run(tc.name, func() {
			// When listing with or without an explicit page.
			queries = nil
			result, err := searchAdapter.ListCharges(ctx, charges.ListChargesInput{
				Namespace: ns,
				Page:      tc.page,
				OrderBy:   "id",
				Order:     tc.order,
			})
			s.Require().NoError(err)

			// Then counts, ordering and page metadata agree with the matching rows.
			s.Equal(tc.page, result.Page)
			s.Equal(len(ids), result.TotalCount)
			actualIDs := make([]string, 0, len(result.Items))
			for _, item := range result.Items {
				actualIDs = append(actualIDs, item.ID.ID)
			}

			s.Equal(tc.expected, actualIDs)
			s.Len(queries, tc.queryCount)
			if tc.page.IsZero() {
				s.NotContains(strings.Join(queries, "\n"), "COUNT(")
			}
		})
	}

	s.Run("empty unpaginated result", func() {
		queries = nil
		result, err := searchAdapter.ListCharges(ctx, charges.ListChargesInput{Namespace: ns + "-empty"})
		s.Require().NoError(err)
		s.Zero(result.TotalCount)
		s.Equal(pagination.Page{}, result.Page)
		s.NotNil(result.Items)
		s.Empty(result.Items)
		s.Len(queries, 1)
		s.NotContains(queries[0], "COUNT(")
	})
}

func (s *ListCustomersToAdvanceSuite) TestListChargesCustomerIDFilter() {
	ctx := s.T().Context()
	ns := "test-list-charges-customer-id-filter"

	firstCustomerID := s.createCustomer(ns)
	secondCustomerID := s.createCustomer(ns)
	thirdCustomerID := s.createCustomer(ns)

	firstChargeID := s.insertFlatFeeCharge(ns, firstCustomerID, meta.ChargeStatusActive, nil)
	secondChargeID := s.insertFlatFeeCharge(ns, secondCustomerID, meta.ChargeStatusActive, nil)
	thirdChargeID := s.insertFlatFeeCharge(ns, thirdCustomerID, meta.ChargeStatusActive, nil)

	listIDs := func(input charges.ListChargesInput) []string {
		s.T().Helper()

		input.Namespace = ns
		input.ChargeTypes = []meta.ChargeType{meta.ChargeTypeFlatFee}

		result, err := s.adapter.ListCharges(ctx, input)
		s.Require().NoError(err)

		out := make([]string, 0, len(result.Items))
		for _, item := range result.Items {
			out = append(out, item.ID.ID)
		}

		return out
	}

	s.ElementsMatch([]string{firstChargeID, secondChargeID, thirdChargeID}, listIDs(charges.ListChargesInput{}))
	s.ElementsMatch([]string{firstChargeID}, listIDs(charges.ListChargesInput{
		CustomerID: &filter.FilterULID{FilterString: filter.FilterString{Eq: &firstCustomerID}},
	}))
	s.ElementsMatch([]string{firstChargeID, secondChargeID}, listIDs(charges.ListChargesInput{
		CustomerID: &filter.FilterULID{FilterString: filter.FilterString{In: &[]string{firstCustomerID, secondCustomerID}}},
	}))
	s.ElementsMatch([]string{secondChargeID, thirdChargeID}, listIDs(charges.ListChargesInput{
		CustomerID: &filter.FilterULID{FilterString: filter.FilterString{Ne: &firstCustomerID}},
	}))
	s.ElementsMatch([]string{secondChargeID}, listIDs(charges.ListChargesInput{
		CustomerIDs: []string{firstCustomerID, secondCustomerID},
		CustomerID:  &filter.FilterULID{FilterString: filter.FilterString{Ne: &firstCustomerID}},
	}))
}

func (s *ListCustomersToAdvanceSuite) TestListChargesByCurrency() {
	ctx := s.T().Context()
	ns := "test-list-charge-currency"
	customerID := s.createCustomer(ns)

	// Given two active charges with different denominations.
	s.insertFlatFeeCharge(ns, customerID, meta.ChargeStatusActive, nil)
	eur, err := s.newFlatFeeCharge(ns, customerID, meta.ChargeStatusActive).
		SetFiatCurrencyCode("EUR").Save(ctx)
	s.Require().NoError(err)

	// The currency filter applies before counting and paginating the charges.
	currency := currencies.NewCurrencyReference("EUR")
	result, err := s.adapter.ListCharges(ctx, charges.ListChargesInput{
		Page:           pagination.Page{PageSize: 1, PageNumber: 1},
		Namespace:      ns,
		ChargeCurrency: &currency,
	})
	s.Require().NoError(err)
	s.Require().Equal(1, result.TotalCount)
	s.Require().Len(result.Items, 1)
	s.Equal(eur.ID, result.Items[0].ID.ID)
}

func (s *ListCustomersToAdvanceSuite) TestListNonFinalCustomerCharges() {
	ctx := s.T().Context()
	ns := "test-list-non-final-customer-charges"
	customerID := s.createCustomer(ns)

	// Given non-final charges without unique references, plus unrelated history.
	createdID := s.insertFlatFeeCharge(ns, customerID, meta.ChargeStatusCreated, nil)
	activeID := s.insertFlatFeeCharge(ns, customerID, meta.ChargeStatusActive, nil)
	deletedStatusID := s.insertFlatFeeCharge(ns, customerID, meta.ChargeStatusDeleted, nil)
	s.insertFlatFeeCharge(ns, customerID, meta.ChargeStatusFinal, nil)
	softDeletedID := s.insertFlatFeeCharge(ns, customerID, meta.ChargeStatusActive, nil)
	_, err := s.dbClient.ChargeFlatFee.UpdateOneID(softDeletedID).
		SetDeletedAt(time.Now().UTC()).
		Save(ctx)
	s.Require().NoError(err)

	s.insertFlatFeeCharge(ns, s.createCustomer(ns), meta.ChargeStatusActive, nil)
	otherNS := ns + "-other"
	s.insertFlatFeeCharge(otherNS, customerID, meta.ChargeStatusActive, nil)

	// When using the customer advancement lookup without pagination.
	result, err := s.adapter.ListCharges(ctx, charges.ListChargesInput{
		Namespace:   ns,
		CustomerIDs: []string{customerID},
		Status:      &filter.FilterString{Nin: &[]string{string(meta.ChargeStatusFinal)}},
	})
	s.Require().NoError(err)

	// Then effective deletion and final status are independent exclusions, and
	// every matching charge remains in creation order without a unique reference.
	s.Equal(3, result.TotalCount)
	s.Require().Len(result.Items, 3)
	s.Equal(createdID, result.Items[0].ID.ID)
	s.Equal(activeID, result.Items[1].ID.ID)
	s.Equal(deletedStatusID, result.Items[2].ID.ID)
	for _, item := range result.Items {
		s.Equal(ns, item.ID.Namespace)
		s.Equal(customerID, item.CustomerID)
	}
}

func (s *ListCustomersToAdvanceSuite) TestListChargesSubscriptionIDFilter() {
	ctx := s.T().Context()
	ns := "test-list-charges-subscription-id-filter"
	activeFrom := time.Now().UTC().Truncate(time.Microsecond)

	// Given two subscriptions for one customer and a manual charge for that customer.
	customerID := s.createCustomer(ns)
	var subscriptionIDs, chargeIDs []string
	for range 2 {
		subscription, err := s.dbClient.Subscription.Create().
			SetNamespace(ns).
			SetCustomerID(customerID).
			SetInvoiceCurrency(currencyx.Code("USD")).
			SetBillingAnchor(activeFrom).
			SetBillingCadence(datetime.ISODurationString("P1M")).
			SetActiveFrom(activeFrom).
			Save(ctx)
		s.Require().NoError(err)

		charge, err := s.newFlatFeeCharge(ns, customerID, meta.ChargeStatusActive).
			SetSubscriptionID(subscription.ID).
			Save(ctx)
		s.Require().NoError(err)

		subscriptionIDs = append(subscriptionIDs, subscription.ID)
		chargeIDs = append(chargeIDs, charge.ID)
	}

	manualCharge, err := s.newFlatFeeCharge(ns, customerID, meta.ChargeStatusActive).
		SetManagedBy(billing.ManuallyManagedLine).
		Save(ctx)
	s.Require().NoError(err)

	unknownID := "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	for _, tt := range []struct {
		name      string
		filter    *filter.FilterULID
		page      pagination.Page
		wantIDs   []string
		wantTotal int
	}{
		{name: "unfiltered", wantIDs: []string{chargeIDs[0], chargeIDs[1], manualCharge.ID}, wantTotal: 3},
		{
			name:      "eq",
			filter:    filter.NewULIDIn(subscriptionIDs[0]),
			wantIDs:   chargeIDs[:1],
			wantTotal: 1,
		},
		{
			name:      "oeq",
			filter:    filter.NewULIDIn(subscriptionIDs...),
			wantIDs:   chargeIDs,
			wantTotal: 2,
		},
		{
			name:      "neq excludes the manual charge",
			filter:    &filter.FilterULID{FilterString: filter.FilterString{Ne: &subscriptionIDs[0]}},
			wantIDs:   chargeIDs[1:],
			wantTotal: 1,
		},
		{
			name:   "unknown subscription",
			filter: filter.NewULIDIn(unknownID),
		},
		{
			name:      "pagination counts only matches",
			filter:    filter.NewULIDIn(subscriptionIDs...),
			page:      pagination.Page{PageNumber: 2, PageSize: 1},
			wantIDs:   []string{slices.Max(chargeIDs)},
			wantTotal: 2,
		},
	} {
		s.Run(tt.name, func() {
			// When listing charges within the customer and subscription filters.
			result, err := s.adapter.ListCharges(s.T().Context(), charges.ListChargesInput{
				Namespace:      ns,
				CustomerIDs:    []string{customerID},
				SubscriptionID: tt.filter,
				Page:           tt.page,
				OrderBy:        "id",
			})
			s.Require().NoError(err)

			// Then only the requested charges contribute to the page and total.
			var ids []string
			for _, item := range result.Items {
				ids = append(ids, item.ID.ID)
			}

			s.ElementsMatch(tt.wantIDs, ids)
			s.Equal(tt.wantTotal, result.TotalCount)
		})
	}
}

func (s *ListCustomersToAdvanceSuite) TestReturnsOnlyEligibleCustomers() {
	ctx := context.Background()
	ns := "test-eligible"
	now := time.Now().UTC().Truncate(time.Microsecond)
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)

	eligibleID := s.createCustomer(ns)
	futureID := s.createCustomer(ns)
	finalID := s.createCustomer(ns)
	deletedID := s.createCustomer(ns)
	nilID := s.createCustomer(ns)

	s.insertFlatFeeCharge(ns, eligibleID, meta.ChargeStatusActive, &past)
	s.insertFlatFeeCharge(ns, futureID, meta.ChargeStatusActive, &future)
	s.insertFlatFeeCharge(ns, finalID, meta.ChargeStatusFinal, &past)
	s.insertFlatFeeCharge(ns, deletedID, meta.ChargeStatusDeleted, &past)
	s.insertFlatFeeCharge(ns, nilID, meta.ChargeStatusActive, nil)

	result, err := s.adapter.ListCustomersToAdvance(ctx, charges.ListCustomersToAdvanceInput{
		Namespaces:      []string{ns},
		AdvanceAfterLTE: now,
	})
	s.Require().NoError(err)

	s.Require().Len(result.Items, 1)
	s.Equal(customer.CustomerID{Namespace: ns, ID: eligibleID}, result.Items[0])
}

func (s *ListCustomersToAdvanceSuite) TestDeduplicatesCustomers() {
	ctx := context.Background()
	ns := "test-dedup"
	past := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	now := time.Now().UTC().Truncate(time.Microsecond)

	custID := s.createCustomer(ns)

	// Same customer with two charges
	s.insertFlatFeeCharge(ns, custID, meta.ChargeStatusActive, &past)
	s.insertFlatFeeCharge(ns, custID, meta.ChargeStatusActive, &past)

	result, err := s.adapter.ListCustomersToAdvance(ctx, charges.ListCustomersToAdvanceInput{
		Namespaces:      []string{ns},
		AdvanceAfterLTE: now,
	})
	s.Require().NoError(err)

	s.Require().Len(result.Items, 1)
	s.Equal(custID, result.Items[0].ID)
}

func (s *ListCustomersToAdvanceSuite) TestStableOrdering() {
	ctx := context.Background()
	past := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	now := time.Now().UTC().Truncate(time.Microsecond)

	nsA := "test-order-a"
	nsB := "test-order-b"

	custA1 := s.createCustomer(nsA)
	custA2 := s.createCustomer(nsA)
	custB1 := s.createCustomer(nsB)
	custB2 := s.createCustomer(nsB)

	// Insert in deliberately non-sorted order
	s.insertFlatFeeCharge(nsB, custB2, meta.ChargeStatusActive, &past)
	s.insertFlatFeeCharge(nsA, custA1, meta.ChargeStatusActive, &past)
	s.insertFlatFeeCharge(nsB, custB1, meta.ChargeStatusActive, &past)
	s.insertFlatFeeCharge(nsA, custA2, meta.ChargeStatusActive, &past)

	result, err := s.adapter.ListCustomersToAdvance(ctx, charges.ListCustomersToAdvanceInput{
		Namespaces:      []string{nsA, nsB},
		AdvanceAfterLTE: now,
	})
	s.Require().NoError(err)
	s.Require().Len(result.Items, 4)

	// Build expected order: sorted by (namespace, customer_id)
	expected := []customer.CustomerID{
		{Namespace: nsA, ID: custA1},
		{Namespace: nsA, ID: custA2},
		{Namespace: nsB, ID: custB1},
		{Namespace: nsB, ID: custB2},
	}
	sort.Slice(expected, func(i, j int) bool {
		if expected[i].Namespace != expected[j].Namespace {
			return expected[i].Namespace < expected[j].Namespace
		}

		return expected[i].ID < expected[j].ID
	})

	s.Equal(expected, result.Items)
}

func (s *ListCustomersToAdvanceSuite) TestPagination() {
	ctx := context.Background()
	ns := "test-pagination"
	past := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Create 5 customers and collect their sorted IDs
	var custIDs []string
	for i := 0; i < 5; i++ {
		custIDs = append(custIDs, s.createCustomer(ns))
	}

	sort.Strings(custIDs)

	for _, id := range custIDs {
		s.insertFlatFeeCharge(ns, id, meta.ChargeStatusActive, &past)
	}

	// Page 1: size 2
	result, err := s.adapter.ListCustomersToAdvance(ctx, charges.ListCustomersToAdvanceInput{
		Page:            pagination.Page{PageSize: 2, PageNumber: 1},
		Namespaces:      []string{ns},
		AdvanceAfterLTE: now,
	})
	s.Require().NoError(err)
	s.Require().Len(result.Items, 2)
	s.Equal(custIDs[0], result.Items[0].ID)
	s.Equal(custIDs[1], result.Items[1].ID)

	// Page 2: size 2
	result, err = s.adapter.ListCustomersToAdvance(ctx, charges.ListCustomersToAdvanceInput{
		Page:            pagination.Page{PageSize: 2, PageNumber: 2},
		Namespaces:      []string{ns},
		AdvanceAfterLTE: now,
	})
	s.Require().NoError(err)
	s.Require().Len(result.Items, 2)
	s.Equal(custIDs[2], result.Items[0].ID)
	s.Equal(custIDs[3], result.Items[1].ID)

	// Page 3: size 2 - last page with 1 item
	result, err = s.adapter.ListCustomersToAdvance(ctx, charges.ListCustomersToAdvanceInput{
		Page:            pagination.Page{PageSize: 2, PageNumber: 3},
		Namespaces:      []string{ns},
		AdvanceAfterLTE: now,
	})
	s.Require().NoError(err)
	s.Require().Len(result.Items, 1)
	s.Equal(custIDs[4], result.Items[0].ID)
}

func (s *ListCustomersToAdvanceSuite) TestNamespaceFilter() {
	ctx := context.Background()
	past := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	now := time.Now().UTC().Truncate(time.Microsecond)

	includeID := s.createCustomer("ns-include")
	s.createCustomer("ns-exclude")
	excludeID := s.createCustomer("ns-exclude")

	s.insertFlatFeeCharge("ns-include", includeID, meta.ChargeStatusActive, &past)
	s.insertFlatFeeCharge("ns-exclude", excludeID, meta.ChargeStatusActive, &past)

	result, err := s.adapter.ListCustomersToAdvance(ctx, charges.ListCustomersToAdvanceInput{
		Namespaces:      []string{"ns-include"},
		AdvanceAfterLTE: now,
	})
	s.Require().NoError(err)

	s.Require().Len(result.Items, 1)
	s.Equal("ns-include", result.Items[0].Namespace)
	s.Equal(includeID, result.Items[0].ID)
}
