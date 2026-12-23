package adapter

import (
	"log/slog"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/openmeterio/openmeter/openmeter/billing"
	chargesmeta "github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	metaadapter "github.com/openmeterio/openmeter/openmeter/billing/charges/meta/adapter"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	currenciestestutils "github.com/openmeterio/openmeter/openmeter/currencies/testutils"
	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	taxcodetestutils "github.com/openmeterio/openmeter/openmeter/taxcode/testutils"
	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/datetime"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

func TestUsageBasedIntentOverrideAdapter(t *testing.T) {
	suite.Run(t, new(UsageBasedIntentOverrideAdapterSuite))
}

type UsageBasedIntentOverrideAdapterSuite struct {
	suite.Suite

	testDB   *testutils.TestDB
	dbClient *entdb.Client
	adapter  usagebased.Adapter
	meta     chargesmeta.Adapter

	taxCodeEnv *taxcodetestutils.TestEnv
}

func (s *UsageBasedIntentOverrideAdapterSuite) SetupSuite() {
	t := s.T()

	s.testDB = testutils.InitPostgresDB(t, testutils.PostgresDBStateAtlasMigrated)
	s.dbClient = entdb.NewClient(entdb.Driver(s.testDB.EntDriver.Driver()))

	metaAdapter, err := metaadapter.New(metaadapter.Config{
		Client: s.dbClient,
		Logger: slog.Default(),
	})
	require.NoError(t, err)

	a, err := New(Config{
		Client:      s.dbClient,
		Logger:      slog.Default(),
		MetaAdapter: metaAdapter,
	})
	require.NoError(t, err)

	s.taxCodeEnv = taxcodetestutils.NewTestEnvFromClient(t, s.dbClient, slog.Default())
	s.adapter = a
	s.meta = metaAdapter
}

func (s *UsageBasedIntentOverrideAdapterSuite) TearDownSuite() {
	s.dbClient.Close()
	s.testDB.EntDriver.Close()
	s.testDB.PGDriver.Close()
}

func (s *UsageBasedIntentOverrideAdapterSuite) TestUpdateAndReadIntentOverride() {
	ctx := s.T().Context()
	namespace := "usagebased-intentoverride-adapter"
	charge := s.createCharge(namespace)

	overrideServicePeriod := timeutil.ClosedPeriod{
		From: time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC),
	}
	overrideFullServicePeriod := timeutil.ClosedPeriod{
		From: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
	}
	overrideBillingPeriod := timeutil.ClosedPeriod{
		From: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC),
	}
	overrideInvoiceAt := time.Date(2026, 1, 21, 0, 0, 0, 0, time.UTC)
	overridePrice := productcatalog.NewPriceFrom(productcatalog.UnitPrice{
		Amount: alpacadecimal.NewFromFloat(0.2),
	})
	overrideDiscounts := billing.Discounts{
		Percentage: &billing.PercentageDiscount{
			PercentageDiscount: productcatalog.PercentageDiscount{
				Percentage: models.NewPercentage(10),
			},
			CorrelationID: ulid.Make().String(),
		},
	}

	s.Require().NoError(charge.Intent.Mutate(chargesmeta.ChangeTargetBase, func(fields *usagebased.IntentMutableFields) error {
		fields.IntentDeletedAt = lo.ToPtr(time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC))
		return nil
	}))
	override := usagebased.IntentMutableFields{
		IntentMutableFields: chargesmeta.IntentMutableFields{
			Name:        "manual usage based",
			Description: lo.ToPtr("manual description"),
			Metadata: models.Metadata{
				"source": "manual",
			},
			ServicePeriod:     overrideServicePeriod,
			FullServicePeriod: overrideFullServicePeriod,
			BillingPeriod:     overrideBillingPeriod,
		},
		InvoiceAt: overrideInvoiceAt,
		Price:     *overridePrice,
		Discounts: overrideDiscounts,
	}

	chargeWithUnsavedOverride := charge.ChargeBase
	chargeWithUnsavedOverride.Intent = usagebased.NewOverridableIntent(chargeWithUnsavedOverride.Intent.GetBaseIntent(), &override)
	_, err := s.adapter.UpdateCharge(ctx, chargeWithUnsavedOverride)
	s.Require().ErrorContains(err, "override does not exist")

	updated, err := s.adapter.UpdateCharge(ctx, charge.ChargeBase)
	s.Require().NoError(err)
	s.NotNil(updated.Intent.GetBaseIntent().IntentDeletedAt)
	fetchedBeforeOverrideCreateUsageBased, err := s.adapter.GetByID(ctx, usagebased.GetByIDInput{
		ChargeID: charge.GetChargeID(),
	})
	s.Require().NoError(err)
	fetchedBeforeOverrideCreate, err := fetchedBeforeOverrideCreateUsageBased.AsCreditThenInvoice()
	s.Require().NoError(err)
	s.Nil(fetchedBeforeOverrideCreate.Intent.GetOverrideLayerMutableFields())
	s.NotNil(fetchedBeforeOverrideCreate.DeletedAt)

	updated, err = s.adapter.CreateChargeOverride(ctx, updated, override)
	s.Require().NoError(err)
	s.Nil(updated.DeletedAt)
	s.requireOverrideMatches(updated.Intent.GetOverrideLayerMutableFields(), overrideServicePeriod, overrideFullServicePeriod, overrideBillingPeriod, overrideInvoiceAt, overridePrice, overrideDiscounts)

	_, err = s.adapter.CreateChargeOverride(ctx, updated, override)
	s.Require().Error(err)

	overrideInvoiceAt = time.Date(2026, 1, 22, 0, 0, 0, 0, time.UTC)
	override = *updated.Intent.GetOverrideLayerMutableFields()
	override.InvoiceAt = overrideInvoiceAt
	updated.Intent = usagebased.NewOverridableIntent(updated.Intent.GetBaseIntent(), &override)
	updated, err = s.adapter.UpdateCharge(ctx, updated)
	s.Require().NoError(err)
	s.requireOverrideMatches(updated.Intent.GetOverrideLayerMutableFields(), overrideServicePeriod, overrideFullServicePeriod, overrideBillingPeriod, overrideInvoiceAt, overridePrice, overrideDiscounts)

	override = *updated.Intent.GetOverrideLayerMutableFields()
	override.Description = nil
	override.Metadata = nil
	updated.Intent = usagebased.NewOverridableIntent(updated.Intent.GetBaseIntent(), &override)
	updated, err = s.adapter.UpdateCharge(ctx, updated)
	s.Require().NoError(err)
	s.Require().NotNil(updated.Intent.GetOverrideLayerMutableFields())
	s.Nil(updated.Intent.GetOverrideLayerMutableFields().Description)
	s.Nil(updated.Intent.GetOverrideLayerMutableFields().Metadata)

	fetchedUsageBased, err := s.adapter.GetByID(ctx, usagebased.GetByIDInput{
		ChargeID: charge.GetChargeID(),
	})
	s.Require().NoError(err)
	fetched, err := fetchedUsageBased.AsCreditThenInvoice()
	s.Require().NoError(err)
	s.Require().NotNil(fetched.Intent.GetOverrideLayerMutableFields())
	// Plan attribution survives persistence and mutable intent overrides.
	s.Equal(&chargesmeta.SubscriptionPlan{Key: "pro", Version: 1}, fetched.Intent.GetBaseIntent().SubscriptionPlan)
	s.Equal(fetched.Intent.GetBaseIntent().SubscriptionPlan, fetched.Intent.GetEffectiveIntent().SubscriptionPlan)
	s.Nil(fetched.Intent.GetOverrideLayerMutableFields().Description)
	s.Nil(fetched.Intent.GetOverrideLayerMutableFields().Metadata)
	s.Equal(updated.Intent.GetBaseIntent().TaxConfig, fetched.Intent.GetTaxConfig())
	s.Equal(updated.Intent.GetBaseIntent().FeatureKey, fetched.Intent.GetFeatureKey())

	fetchedByIDs, err := s.adapter.GetByIDs(ctx, usagebased.GetByIDsInput{
		Namespace: namespace,
		IDs:       []string{charge.ID},
	})
	s.Require().NoError(err)
	s.Require().Len(fetchedByIDs, 1)
	fetchedByID, err := fetchedByIDs[0].AsCreditThenInvoice()
	s.Require().NoError(err)
	s.Require().NotNil(fetchedByID.Intent.GetOverrideLayerMutableFields())
	s.Nil(fetchedByID.Intent.GetOverrideLayerMutableFields().Description)
	s.Nil(fetchedByID.Intent.GetOverrideLayerMutableFields().Metadata)

	cleared, err := s.adapter.DeleteChargeOverride(ctx, fetched.ChargeBase)
	s.Require().NoError(err)
	s.Nil(cleared.Intent.GetOverrideLayerMutableFields())
	s.NotNil(cleared.DeletedAt)

	fetchedAfterClearUsageBased, err := s.adapter.GetByID(ctx, usagebased.GetByIDInput{
		ChargeID: charge.GetChargeID(),
	})
	s.Require().NoError(err)
	fetchedAfterClear, err := fetchedAfterClearUsageBased.AsCreditThenInvoice()
	s.Require().NoError(err)
	s.Nil(fetchedAfterClear.Intent.GetOverrideLayerMutableFields())
	s.NotNil(fetchedAfterClear.DeletedAt)
}

func (s *UsageBasedIntentOverrideAdapterSuite) TestDeleteChargeWithIntentOverrideDeletesOverrideIntent() {
	ctx := s.T().Context()
	namespace := "usagebased-intentoverride-delete"
	charge := s.createCharge(namespace)
	deletedAt := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	clock.FreezeTime(deletedAt)
	defer clock.UnFreeze()

	baseIntent := charge.Intent.GetBaseIntent()
	override := usagebased.IntentMutableFields{
		IntentMutableFields: chargesmeta.IntentMutableFields{
			Name:              "manual usage based",
			ServicePeriod:     baseIntent.ServicePeriod,
			FullServicePeriod: baseIntent.FullServicePeriod,
			BillingPeriod:     baseIntent.BillingPeriod,
		},
		InvoiceAt: baseIntent.InvoiceAt,
		Price:     baseIntent.Price,
		Discounts: baseIntent.Discounts,
	}

	chargeWithUnsavedOverride := charge.ChargeBase
	chargeWithUnsavedOverride.Intent = usagebased.NewOverridableIntent(baseIntent, &override)
	_, err := s.adapter.UpdateCharge(ctx, chargeWithUnsavedOverride)
	s.Require().ErrorContains(err, "override does not exist")

	updated := charge.ChargeBase
	updated, err = s.adapter.UpdateCharge(ctx, updated)
	s.Require().NoError(err)
	updated, err = s.adapter.CreateChargeOverride(ctx, updated, override)
	s.Require().NoError(err)
	s.Require().NotNil(updated.Intent.GetOverrideLayerMutableFields())
	s.Nil(updated.Intent.GetBaseIntent().IntentDeletedAt)
	s.Nil(updated.Intent.GetOverrideLayerMutableFields().IntentDeletedAt)
	s.Nil(updated.DeletedAt)

	s.Require().NoError(s.adapter.DeleteCharge(ctx, usagebased.CreditThenInvoiceCharge{ChargeBase: updated}))

	fetchedUsageBased, err := s.adapter.GetByID(ctx, usagebased.GetByIDInput{
		ChargeID: charge.GetChargeID(),
	})
	s.Require().NoError(err)
	fetched, err := fetchedUsageBased.AsCreditThenInvoice()
	s.Require().NoError(err)
	s.Equal(usagebased.StatusDeleted, fetched.Status)
	s.Nil(fetched.Intent.GetBaseIntent().IntentDeletedAt)
	s.Require().NotNil(fetched.Intent.GetOverrideLayerMutableFields())
	s.Require().NotNil(fetched.Intent.GetOverrideLayerMutableFields().IntentDeletedAt)
	s.Require().NotNil(fetched.DeletedAt)
	s.Equal(deletedAt, *fetched.Intent.GetOverrideLayerMutableFields().IntentDeletedAt)
	s.Equal(deletedAt, *fetched.DeletedAt)
}

// newTestUnitConfig builds a deterministic unit config for round-trip assertions.
func newTestUnitConfig(factor int64, displayUnit string) *productcatalog.UnitConfig {
	return &productcatalog.UnitConfig{
		Operation:        productcatalog.UnitConfigOperationDivide,
		ConversionFactor: alpacadecimal.NewFromInt(factor),
		Rounding:         productcatalog.UnitConfigRoundingModeCeiling,
		Precision:        0,
		DisplayUnit:      lo.ToPtr(displayUnit),
	}
}

// TestUnitConfigRoundTrip verifies unit_config persists through the charge write
// sites. unit_config is a mutable field in IntentMutableFields (alongside price),
// so it round-trips through both the base layer (create/update/clear) and the
// override layer (create/update/clear).
func (s *UsageBasedIntentOverrideAdapterSuite) TestUnitConfigRoundTrip() {
	ctx := s.T().Context()
	namespace := "usagebased-unitconfig-adapter"
	charge := s.createCharge(namespace)

	// base create→read: createCharge persisted a base unit_config (divide 1000)
	fetchedUsageBased, err := s.adapter.GetByID(ctx, usagebased.GetByIDInput{ChargeID: charge.GetChargeID()})
	s.Require().NoError(err)
	fetched, err := fetchedUsageBased.AsCreditThenInvoice()
	s.Require().NoError(err)
	s.Require().NotNil(fetched.Intent.GetBaseIntent().UnitConfig)
	s.True(fetched.Intent.GetBaseIntent().UnitConfig.Equal(newTestUnitConfig(1000, "K")))

	// base update→read: the base unit_config is mutable (lives alongside price)
	s.Require().NoError(fetched.Intent.Mutate(chargesmeta.ChangeTargetBase, func(f *usagebased.IntentMutableFields) error {
		f.UnitConfig = newTestUnitConfig(1000000, "M")
		return nil
	}))
	updated, err := s.adapter.UpdateCharge(ctx, fetched.ChargeBase)
	s.Require().NoError(err)
	s.True(updated.Intent.GetBaseIntent().UnitConfig.Equal(newTestUnitConfig(1000000, "M")))

	fetchedUsageBased, err = s.adapter.GetByID(ctx, usagebased.GetByIDInput{ChargeID: charge.GetChargeID()})
	s.Require().NoError(err)
	fetched, err = fetchedUsageBased.AsCreditThenInvoice()
	s.Require().NoError(err)
	s.True(fetched.Intent.GetBaseIntent().UnitConfig.Equal(newTestUnitConfig(1000000, "M")))

	// base clear→read
	s.Require().NoError(fetched.Intent.Mutate(chargesmeta.ChangeTargetBase, func(f *usagebased.IntentMutableFields) error {
		f.UnitConfig = nil
		return nil
	}))
	updated, err = s.adapter.UpdateCharge(ctx, fetched.ChargeBase)
	s.Require().NoError(err)
	s.Nil(updated.Intent.GetBaseIntent().UnitConfig)

	fetchedUsageBased, err = s.adapter.GetByID(ctx, usagebased.GetByIDInput{ChargeID: charge.GetChargeID()})
	s.Require().NoError(err)
	fetched, err = fetchedUsageBased.AsCreditThenInvoice()
	s.Require().NoError(err)
	s.Nil(fetched.Intent.GetBaseIntent().UnitConfig)

	// override create→read: the override layer carries its own unit_config snapshot
	baseIntent := fetched.Intent.GetBaseIntent()
	override := usagebased.IntentMutableFields{
		IntentMutableFields: chargesmeta.IntentMutableFields{
			Name:              "override with unit config",
			ServicePeriod:     baseIntent.ServicePeriod,
			FullServicePeriod: baseIntent.FullServicePeriod,
			BillingPeriod:     baseIntent.BillingPeriod,
		},
		InvoiceAt:  baseIntent.InvoiceAt,
		Price:      baseIntent.Price,
		Discounts:  baseIntent.Discounts,
		UnitConfig: newTestUnitConfig(1000, "K"),
	}
	withOverride, err := s.adapter.CreateChargeOverride(ctx, fetched.ChargeBase, override)
	s.Require().NoError(err)
	s.Require().NotNil(withOverride.Intent.GetOverrideLayerMutableFields())
	s.True(withOverride.Intent.GetOverrideLayerMutableFields().UnitConfig.Equal(newTestUnitConfig(1000, "K")))

	fetchedUsageBased, err = s.adapter.GetByID(ctx, usagebased.GetByIDInput{ChargeID: charge.GetChargeID()})
	s.Require().NoError(err)
	fetched, err = fetchedUsageBased.AsCreditThenInvoice()
	s.Require().NoError(err)
	s.Require().NotNil(fetched.Intent.GetOverrideLayerMutableFields())
	s.True(fetched.Intent.GetOverrideLayerMutableFields().UnitConfig.Equal(newTestUnitConfig(1000, "K")))

	// override update→read
	override = *fetched.Intent.GetOverrideLayerMutableFields()
	override.UnitConfig = newTestUnitConfig(1000000, "M")
	fetched.Intent = usagebased.NewOverridableIntent(fetched.Intent.GetBaseIntent(), &override)
	updated, err = s.adapter.UpdateCharge(ctx, fetched.ChargeBase)
	s.Require().NoError(err)
	s.True(updated.Intent.GetOverrideLayerMutableFields().UnitConfig.Equal(newTestUnitConfig(1000000, "M")))

	fetchedUsageBased, err = s.adapter.GetByID(ctx, usagebased.GetByIDInput{ChargeID: charge.GetChargeID()})
	s.Require().NoError(err)
	fetched, err = fetchedUsageBased.AsCreditThenInvoice()
	s.Require().NoError(err)
	s.True(fetched.Intent.GetOverrideLayerMutableFields().UnitConfig.Equal(newTestUnitConfig(1000000, "M")))

	// override clear→read
	override = *fetched.Intent.GetOverrideLayerMutableFields()
	override.UnitConfig = nil
	fetched.Intent = usagebased.NewOverridableIntent(fetched.Intent.GetBaseIntent(), &override)
	updated, err = s.adapter.UpdateCharge(ctx, fetched.ChargeBase)
	s.Require().NoError(err)
	s.Nil(updated.Intent.GetOverrideLayerMutableFields().UnitConfig)

	fetchedUsageBased, err = s.adapter.GetByID(ctx, usagebased.GetByIDInput{ChargeID: charge.GetChargeID()})
	s.Require().NoError(err)
	fetched, err = fetchedUsageBased.AsCreditThenInvoice()
	s.Require().NoError(err)
	s.Require().NotNil(fetched.Intent.GetOverrideLayerMutableFields())
	s.Nil(fetched.Intent.GetOverrideLayerMutableFields().UnitConfig)
}

func (s *UsageBasedIntentOverrideAdapterSuite) TestUpdateSubscriptionReference() {
	// Given a usage-based charge associated with one materialized phase and item.
	ctx := s.T().Context()
	namespace := "usagebased-subscription-reference-adapter"
	customerID := s.createCustomer(namespace)
	activeFrom := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	subscription, err := s.dbClient.Subscription.Create().
		SetNamespace(namespace).
		SetCustomerID(customerID).
		SetInvoiceCurrency(currencyx.Code("USD")).
		SetBillingAnchor(activeFrom).
		SetBillingCadence(datetime.ISODurationString("P1M")).
		SetActiveFrom(activeFrom).
		Save(ctx)
	s.Require().NoError(err)

	createPhaseAndItem := func(phaseKey, itemKey string) (string, string) {
		phase, err := s.dbClient.SubscriptionPhase.Create().
			SetNamespace(namespace).
			SetSubscriptionID(subscription.ID).
			SetKey(phaseKey).
			SetName(phaseKey).
			SetActiveFrom(activeFrom).
			Save(ctx)
		s.Require().NoError(err)

		item, err := s.dbClient.SubscriptionItem.Create().
			SetNamespace(namespace).
			SetPhaseID(phase.ID).
			SetKey(itemKey).
			SetName(itemKey).
			SetActiveFrom(activeFrom).
			Save(ctx)
		s.Require().NoError(err)

		return phase.ID, item.ID
	}
	originalPhaseID, originalItemID := createPhaseAndItem("original-phase", "original-item")
	updatedPhaseID, updatedItemID := createPhaseAndItem("updated-phase", "updated-item")
	originalReference := &chargesmeta.SubscriptionReference{
		SubscriptionID: subscription.ID,
		PhaseID:        originalPhaseID,
		ItemID:         originalItemID,
	}
	charge := s.createChargeForCustomer(namespace, customerID, originalReference)

	// When the dedicated updater receives a valid subscription/phase/item ownership chain.
	err = s.adapter.UpdateSubscriptionReference(ctx, chargesmeta.UpdateSubscriptionReferenceInput{
		ChargeID: charge.GetChargeID(),
		Target: chargesmeta.SubscriptionReference{
			SubscriptionID: subscription.ID,
			PhaseID:        updatedPhaseID,
			ItemID:         updatedItemID,
		},
	})

	// Then the physical references are updated independently from ordinary charge updates.
	s.Require().NoError(err)

	otherSubscription, err := s.dbClient.Subscription.Create().
		SetNamespace(namespace).
		SetCustomerID(customerID).
		SetInvoiceCurrency(currencyx.Code("USD")).
		SetBillingAnchor(activeFrom).
		SetBillingCadence(datetime.ISODurationString("P1M")).
		SetActiveFrom(activeFrom).
		Save(ctx)
	s.Require().NoError(err)
	otherPhase, err := s.dbClient.SubscriptionPhase.Create().
		SetNamespace(namespace).
		SetSubscriptionID(otherSubscription.ID).
		SetKey("other-phase").
		SetName("other-phase").
		SetActiveFrom(activeFrom).
		Save(ctx)
	s.Require().NoError(err)
	otherItem, err := s.dbClient.SubscriptionItem.Create().
		SetNamespace(namespace).
		SetPhaseID(otherPhase.ID).
		SetKey("other-item").
		SetName("other-item").
		SetActiveFrom(activeFrom).
		Save(ctx)
	s.Require().NoError(err)

	// When the target graph is valid but belongs to a different subscription than the charge.
	err = s.adapter.UpdateSubscriptionReference(ctx, chargesmeta.UpdateSubscriptionReferenceInput{
		ChargeID: charge.GetChargeID(),
		Target: chargesmeta.SubscriptionReference{
			SubscriptionID: otherSubscription.ID,
			PhaseID:        otherPhase.ID,
			ItemID:         otherItem.ID,
		},
	})

	// Then the charge's immutable subscription identity prevents the update.
	s.Require().Error(err)
	s.True(models.IsGenericPreConditionFailedError(err))

	// When ordinary UpdateCharge receives stale physical references.
	baseIntent := charge.Intent.GetBaseIntent()
	baseIntent.Subscription = originalReference
	charge.Intent = usagebased.NewOverridableIntent(baseIntent, nil)
	updatedBase, err := s.adapter.UpdateCharge(ctx, charge.ChargeBase)
	s.Require().NoError(err)

	// Then the dedicated update remains authoritative because routine aggregate
	// persistence treats the references as immutable.
	s.Require().NotNil(updatedBase.Intent.GetSubscription())
	s.Equal(updatedPhaseID, updatedBase.Intent.GetSubscription().PhaseID)
	s.Equal(updatedItemID, updatedBase.Intent.GetSubscription().ItemID)
	fetchedUsageBased, err := s.adapter.GetByID(ctx, usagebased.GetByIDInput{ChargeID: charge.GetChargeID()})
	s.Require().NoError(err)
	fetched, err := fetchedUsageBased.AsCreditThenInvoice()
	s.Require().NoError(err)
	s.Require().NotNil(fetched.Intent.GetSubscription())
	s.Equal(updatedPhaseID, fetched.Intent.GetSubscription().PhaseID)
	s.Equal(updatedItemID, fetched.Intent.GetSubscription().ItemID)
}

func (s *UsageBasedIntentOverrideAdapterSuite) requireOverrideMatches(
	override *usagebased.IntentMutableFields,
	servicePeriod timeutil.ClosedPeriod,
	fullServicePeriod timeutil.ClosedPeriod,
	billingPeriod timeutil.ClosedPeriod,
	invoiceAt time.Time,
	price *productcatalog.Price,
	discounts billing.Discounts,
) {
	s.T().Helper()

	s.Require().NotNil(override)
	s.Equal("manual usage based", override.Name)
	s.Equal("manual description", lo.FromPtr(override.Description))
	s.Equal(models.Metadata{"source": "manual"}, override.Metadata)
	s.Equal(servicePeriod, override.ServicePeriod)
	s.Equal(fullServicePeriod, override.FullServicePeriod)
	s.Equal(billingPeriod, override.BillingPeriod)
	s.Equal(invoiceAt, override.InvoiceAt)
	s.Equal(lo.FromPtr(price), override.Price)
	s.Equal(discounts, override.Discounts)
}

func (s *UsageBasedIntentOverrideAdapterSuite) createCharge(namespace string) usagebased.CreditThenInvoiceCharge {
	s.T().Helper()

	return s.createChargeForCustomer(namespace, s.createCustomer(namespace), nil)
}

func (s *UsageBasedIntentOverrideAdapterSuite) createChargeForCustomer(namespace, customerID string, subscription *chargesmeta.SubscriptionReference) usagebased.CreditThenInvoiceCharge {
	s.T().Helper()

	taxCodeID := s.taxCodeEnv.CreateTaxCode(s.T(), namespace).ID
	featureID := ulid.Make().String()
	featureKey := namespace + "-feature"
	s.createFeature(namespace, featureID, featureKey)
	servicePeriod := timeutil.ClosedPeriod{
		From: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
	}

	createdCharges, err := s.adapter.CreateCharges(s.T().Context(), usagebased.CreateChargesAdapterInput{
		Namespace: namespace,
		Intents: []usagebased.CreateIntentAdapterInput{
			{
				Intent: usagebased.Intent{
					Intent: chargesmeta.Intent{
						SubscriptionPlan: &chargesmeta.SubscriptionPlan{Key: "pro", Version: 1},
						ManagedBy:        billing.SubscriptionManagedLine,
						CustomerID:       customerID,
						Currency:         currenciestestutils.NewFiatCurrency(s.T(), "USD"),
						Subscription:     subscription,
						TaxConfig: productcatalog.TaxCodeConfig{
							TaxCodeID: taxCodeID,
						},
					},
					IntentMutableFields: usagebased.IntentMutableFields{
						IntentMutableFields: chargesmeta.IntentMutableFields{
							Name:              "usage-based-charge",
							ServicePeriod:     servicePeriod,
							FullServicePeriod: servicePeriod,
							BillingPeriod:     servicePeriod,
						},
						InvoiceAt: servicePeriod.To,
						Price: *productcatalog.NewPriceFrom(productcatalog.UnitPrice{
							Amount: alpacadecimal.NewFromFloat(0.1),
						}),
						UnitConfig: newTestUnitConfig(1000, "K"),
					},
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					FeatureKey:     featureKey,
				}.AsOverridableIntent(),
				FeatureID:    featureID,
				RatingEngine: usagebased.RatingEngineDelta,
			},
		},
	})
	s.Require().NoError(err)
	s.Require().Len(createdCharges, 1)
	charge, err := createdCharges[0].AsCreditThenInvoice()
	s.Require().NoError(err)
	s.Nil(charge.Intent.GetOverrideLayerMutableFields())

	return charge
}

func (s *UsageBasedIntentOverrideAdapterSuite) createCustomer(namespace string) string {
	s.T().Helper()

	customer, err := s.dbClient.Customer.Create().
		SetNamespace(namespace).
		SetName("test-customer").
		Save(s.T().Context())
	s.Require().NoError(err)

	return customer.ID
}

func (s *UsageBasedIntentOverrideAdapterSuite) createFeature(namespace, featureID, featureKey string) {
	s.T().Helper()

	_, err := s.dbClient.Feature.Create().
		SetNamespace(namespace).
		SetID(featureID).
		SetName("test-feature").
		SetKey(featureKey).
		Save(s.T().Context())
	s.Require().NoError(err)
}
