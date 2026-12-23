package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/invopop/gobl/currency"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee"
	chargesmeta "github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	chargestestutils "github.com/openmeterio/openmeter/openmeter/billing/charges/testutils"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/billing/worker/subscriptionsync"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	currencyadapter "github.com/openmeterio/openmeter/openmeter/currencies/adapter"
	currencyservice "github.com/openmeterio/openmeter/openmeter/currencies/service"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/plan"
	"github.com/openmeterio/openmeter/openmeter/subscription"
	"github.com/openmeterio/openmeter/openmeter/subscription/patch"
	"github.com/openmeterio/openmeter/openmeter/taxcode"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/datetime"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

type CreditsOnlySubscriptionHandlerTestSuite struct {
	SuiteBase
}

type expectedFlatFeeCharge struct {
	ChildUniqueReferenceIDs []string
	ServicePeriods          []timeutil.ClosedPeriod
	FullServicePeriods      []timeutil.ClosedPeriod
	BillingPeriods          []timeutil.ClosedPeriod
	InvoiceAt               []time.Time
	AmountBeforeProration   []alpacadecimal.Decimal
	AmountAfterProration    []alpacadecimal.Decimal
}

func (e expectedFlatFeeCharge) Indexes(indexes ...int) expectedFlatFeeCharge {
	return expectedFlatFeeCharge{
		ChildUniqueReferenceIDs: lo.Map(indexes, func(index int, _ int) string { return e.ChildUniqueReferenceIDs[index] }),
		ServicePeriods:          lo.Map(indexes, func(index int, _ int) timeutil.ClosedPeriod { return e.ServicePeriods[index] }),
		FullServicePeriods:      lo.Map(indexes, func(index int, _ int) timeutil.ClosedPeriod { return e.FullServicePeriods[index] }),
		BillingPeriods:          lo.Map(indexes, func(index int, _ int) timeutil.ClosedPeriod { return e.BillingPeriods[index] }),
		InvoiceAt:               lo.Map(indexes, func(index int, _ int) time.Time { return e.InvoiceAt[index] }),
		AmountBeforeProration:   lo.Map(indexes, func(index int, _ int) alpacadecimal.Decimal { return e.amountBeforeProration(index) }),
		AmountAfterProration:    lo.Map(indexes, func(index int, _ int) alpacadecimal.Decimal { return e.amountAfterProration(index) }),
	}
}

func (e expectedFlatFeeCharge) amountBeforeProration(index int) alpacadecimal.Decimal {
	if len(e.AmountBeforeProration) == 0 {
		return alpacadecimal.NewFromFloat(100)
	}

	return e.AmountBeforeProration[index]
}

func (e expectedFlatFeeCharge) amountAfterProration(index int) alpacadecimal.Decimal {
	if len(e.AmountAfterProration) == 0 {
		return alpacadecimal.NewFromFloat(100)
	}

	return e.AmountAfterProration[index]
}

type expectedUsageBasedCharge struct {
	ChildUniqueReferenceIDs []string
	ServicePeriods          []timeutil.ClosedPeriod
	FullServicePeriods      []timeutil.ClosedPeriod
	BillingPeriods          []timeutil.ClosedPeriod
	InvoiceAt               []time.Time
	FeatureKey              string
	Price                   productcatalog.Price
}

func TestCreditsOnlySubscriptionHandlerScenarios(t *testing.T) {
	suite.Run(t, new(CreditsOnlySubscriptionHandlerTestSuite))
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) SetupSuite() {
	s.SuiteBase.SetupSuite()
	handlers := chargestestutils.NewMockHandlers()

	s.setupChargesService(chargestestutils.Config{
		Client:                s.DBClient,
		Logger:                slog.Default(),
		BillingService:        s.BillingService,
		FeatureMeterResolver:  s.FeatureMeterResolver,
		StreamingConnector:    s.MockStreamingConnector,
		TaxCodeService:        s.TaxCodeEnv.Service,
		CustomerService:       s.CustomerService,
		SubscriptionService:   s.SubscriptionService,
		FlatFeeHandler:        handlers.FlatFee,
		CreditPurchaseHandler: handlers.CreditPurchase,
		UsageBasedHandler:     handlers.UsageBased,
	})
}

// TODO: Cover this scenario under credit_then_invoice too.
func (s *CreditsOnlySubscriptionHandlerTestSuite) TestUnschedulingAndReplacingFutureItemDoesNotReuseChargeIdentity() {
	ctx := s.testContext()
	startAt := s.mustParseTime("2024-01-01T00:00:00Z")
	firstEditAt := s.mustParseTime("2024-01-15T00:00:00Z")
	replacementEditAt := s.mustParseTime("2024-01-20T00:00:00Z")
	syncUntil := s.mustParseTime("2024-02-15T00:00:00Z")

	clock.SetTime(startAt)
	defer clock.ResetTime()

	// Customer creates the subscription:
	//   subscription items:
	//   - v[0] $100 [Jan 1, infinity) (billed monthly)
	//   Charges:
	//   - none until asynchronous subscription sync runs
	subscriptionView := s.createSubscriptionFromPlanAt(plan.CreatePlanInput{
		NamespacedModel: models.NamespacedModel{Namespace: s.Namespace},
		Plan: productcatalog.Plan{
			PlanMeta: productcatalog.PlanMeta{
				Name:           "Credits Only Flat Fee Scheduled Replacement",
				Key:            "credits-only-flat-fee-scheduled-replacement",
				Version:        1,
				Currency:       currencies.NewCurrencyReference(currencyx.Code(currency.USD)),
				SettlementMode: productcatalog.CreditOnlySettlementMode,
				BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
				ProRatingConfig: productcatalog.ProRatingConfig{
					Enabled: true,
					Mode:    productcatalog.ProRatingModeProratePrices,
				},
			},
			Phases: []productcatalog.Phase{
				{
					PhaseMeta: s.phaseMeta("default", ""),
					RateCards: productcatalog.RateCards{
						&productcatalog.FlatFeeRateCard{
							RateCardMeta: productcatalog.RateCardMeta{
								Name: "flat-fee",
								Key:  "flat-fee",
								Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
									Amount:      alpacadecimal.NewFromInt(100),
									PaymentTerm: productcatalog.InAdvancePaymentTerm,
								}),
							},
							BillingCadence: lo.ToPtr(datetime.MustParseDuration(s.T(), "P1M")),
						},
					},
				},
			},
		},
	}, startAt)

	// Customer schedules a replacement for the next billing boundary:
	//   subscription items:
	//   - v[0] $100 [Jan 1, Feb 1) (billed monthly)
	//   - v[1] $200 [Feb 1, infinity) (billed monthly)
	//   Charges:
	//   - none
	clock.SetTime(firstEditAt)
	scheduledView, err := s.SubscriptionWorkflowService.EditRunning(ctx, subscriptionView.Subscription.NamespacedID, []subscription.Patch{
		patch.PatchRemoveItem{
			PhaseKey: "default",
			ItemKey:  "flat-fee",
		},
		subscriptionAddItem{
			PhaseKey: "default",
			ItemKey:  "flat-fee",
			Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
				Amount:      alpacadecimal.NewFromInt(200),
				PaymentTerm: productcatalog.InAdvancePaymentTerm,
			}),
			BillingCadence: lo.ToPtr(datetime.MustParseDuration(s.T(), "P1M")),
		}.AsPatch(),
	}, subscription.Timing{Enum: lo.ToPtr(subscription.TimingNextBillingCycle)})
	s.Require().NoError(err)
	s.Require().Len(scheduledView.Phases[0].ItemsByKey["flat-fee"], 2)
	originalFutureItemID := scheduledView.Phases[0].ItemsByKey["flat-fee"][1].SubscriptionItem.ID

	// Subscription sync provisions the current view through the February billing period:
	//   subscription items:
	//   - unchanged (billed monthly)
	//   Charges:
	//   - v[0]/period[0] $100 [Jan 1, Feb 1)
	//   - v[1]/period[0] $200 [Feb 1, Mar 1)
	s.Require().NoError(s.Service.SyncByID(ctx, scheduledView.Subscription.NamespacedID, syncUntil))
	futureChildID := recurringLineMatcher{
		PhaseKey:  "default",
		ItemKey:   "flat-fee",
		Version:   1,
		PeriodMin: 0,
		PeriodMax: 0,
	}.ChildIDs(subscriptionView.Subscription.ID)[0]
	initialCharges, err := s.Charges.ListCharges(ctx, charges.ListChargesInput{
		Namespace:      s.Namespace,
		SubscriptionID: filter.NewULIDIn(subscriptionView.Subscription.ID),
		ChargeTypes:    []chargesmeta.ChargeType{chargesmeta.ChargeTypeFlatFee},
	})
	s.Require().NoError(err)
	originalFutureCharge, found := lo.Find(initialCharges.Items, func(charge charges.Charge) bool {
		uniqueReferenceID, err := charge.GetUniqueReferenceID()
		s.Require().NoError(err)

		return lo.FromPtr(uniqueReferenceID) == futureChildID
	})
	s.Require().True(found)

	// Customer unschedules the future replacement:
	//   subscription items:
	//   - v[0] $100 [Jan 1, infinity) (billed monthly); the original v[1] item row is archived
	//   Charges:
	//   - unchanged; v[1]/period[0] still references the archived $200 item
	clock.SetTime(replacementEditAt)
	unscheduledView, err := s.SubscriptionWorkflowService.EditRunning(ctx, subscriptionView.Subscription.NamespacedID, []subscription.Patch{
		patch.PatchUnscheduleEdit{},
	}, s.timingImmediate())
	s.Require().NoError(err)
	s.Require().Len(unscheduledView.Phases[0].ItemsByKey["flat-fee"], 1)

	// Customer replaces the active item immediately:
	//   subscription items:
	//   - v[0] $100 [Jan 1, Jan 20) (billed monthly)
	//   - v[1] $300 [Jan 20, infinity) (billed monthly); the new item has a new ID but occupies the archived item's v[1] position
	//   Charges:
	//   - unchanged; v[1]/period[0] still references the archived $200 item
	replacedView, err := s.SubscriptionWorkflowService.EditRunning(ctx, subscriptionView.Subscription.NamespacedID, []subscription.Patch{
		patch.PatchRemoveItem{
			PhaseKey: "default",
			ItemKey:  "flat-fee",
		},
		subscriptionAddItem{
			PhaseKey: "default",
			ItemKey:  "flat-fee",
			Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
				Amount:      alpacadecimal.NewFromInt(300),
				PaymentTerm: productcatalog.InAdvancePaymentTerm,
			}),
			BillingCadence: lo.ToPtr(datetime.MustParseDuration(s.T(), "P1M")),
		}.AsPatch(),
	}, s.timingImmediate())
	s.Require().NoError(err)
	s.Require().Len(replacedView.Phases[0].ItemsByKey["flat-fee"], 2)
	replacementItemID := replacedView.Phases[0].ItemsByKey["flat-fee"][1].SubscriptionItem.ID
	s.NotEqual(originalFutureItemID, replacementItemID)

	// Customer schedules one more replacement for the same Feb 1 boundary:
	//   subscription items:
	//   - v[0] $100 [Jan 1, Jan 20) (billed monthly)
	//   - v[1] $300 [Jan 20, Feb 1) (billed monthly); changing active_to recreates the row with another new ID
	//   - v[2] $400 [Feb 1, infinity) (billed monthly)
	//   Charges:
	//   - unchanged; v[1]/period[0] is still the old $200 charge for [Feb 1, Mar 1)
	rescheduledView, err := s.SubscriptionWorkflowService.EditRunning(ctx, subscriptionView.Subscription.NamespacedID, []subscription.Patch{
		patch.PatchRemoveItem{
			PhaseKey: "default",
			ItemKey:  "flat-fee",
		},
		subscriptionAddItem{
			PhaseKey: "default",
			ItemKey:  "flat-fee",
			Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
				Amount:      alpacadecimal.NewFromInt(400),
				PaymentTerm: productcatalog.InAdvancePaymentTerm,
			}),
			BillingCadence: lo.ToPtr(datetime.MustParseDuration(s.T(), "P1M")),
		}.AsPatch(),
	}, subscription.Timing{Enum: lo.ToPtr(subscription.TimingNextBillingCycle)})
	s.Require().NoError(err)

	versions := rescheduledView.Phases[0].ItemsByKey["flat-fee"]
	s.Require().Len(versions, 3)
	s.NotEqual(originalFutureItemID, versions[1].SubscriptionItem.ID)
	s.NotEqual(replacementItemID, versions[1].SubscriptionItem.ID)

	// Subscription sync:
	//   Charges:
	//   - the old v[1]/period[0] $200 charge is deleted
	//   - a new v[1]/period[0] $300 charge covers [Jan 20, Feb 1) and references the replacement item
	s.Require().NoError(s.Service.SyncByID(ctx, rescheduledView.Subscription.NamespacedID, syncUntil))
	reconciledCharges, err := s.Charges.ListCharges(ctx, charges.ListChargesInput{
		Namespace:      s.Namespace,
		SubscriptionID: filter.NewULIDIn(subscriptionView.Subscription.ID),
		ChargeTypes:    []chargesmeta.ChargeType{chargesmeta.ChargeTypeFlatFee},
	})
	s.Require().NoError(err)
	reconciledFutureCharge, found := lo.Find(reconciledCharges.Items, func(charge charges.Charge) bool {
		uniqueReferenceID, err := charge.GetUniqueReferenceID()
		s.Require().NoError(err)

		return lo.FromPtr(uniqueReferenceID) == futureChildID
	})
	s.Require().True(found)
	reconciledFlatFeeCharge, err := reconciledFutureCharge.AsFlatFeeCharge()
	s.Require().NoError(err)
	s.NotEqual(originalFutureCharge.GetID(), reconciledFutureCharge.GetID())
	s.Equal(alpacadecimal.NewFromInt(300), reconciledFlatFeeCharge.Intent.GetBaseIntent().AmountBeforeProration)
	s.Equal(timeutil.ClosedPeriod{From: replacementEditAt, To: s.mustParseTime("2024-02-01T00:00:00Z")}, reconciledFlatFeeCharge.Intent.GetBaseIntent().ServicePeriod)
	s.Require().NotNil(reconciledFlatFeeCharge.Intent.GetSubscription())
	s.Equal(versions[1].SubscriptionItem.ID, reconciledFlatFeeCharge.Intent.GetSubscription().ItemID)

	deletedCharge, err := s.Charges.GetByID(ctx, charges.GetByIDInput{
		ChargeID: chargesmeta.ChargeID{Namespace: s.Namespace, ID: originalFutureCharge.GetID()},
	})
	s.Require().NoError(err)
	deletedFlatFeeCharge, err := deletedCharge.AsFlatFeeCharge()
	s.Require().NoError(err)
	s.Equal(flatfee.StatusDeleted, deletedFlatFeeCharge.Status)

	// Repeating the same sync converges without replacing the new charge again.
	s.Require().NoError(s.Service.SyncByID(ctx, rescheduledView.Subscription.NamespacedID, syncUntil))
	stableCharges, err := s.Charges.ListCharges(ctx, charges.ListChargesInput{
		Namespace:      s.Namespace,
		SubscriptionID: filter.NewULIDIn(subscriptionView.Subscription.ID),
		ChargeTypes:    []chargesmeta.ChargeType{chargesmeta.ChargeTypeFlatFee},
	})
	s.Require().NoError(err)
	stableFutureCharge, found := lo.Find(stableCharges.Items, func(charge charges.Charge) bool {
		uniqueReferenceID, err := charge.GetUniqueReferenceID()
		s.Require().NoError(err)

		return lo.FromPtr(uniqueReferenceID) == futureChildID
	})
	s.Require().True(found)
	s.Equal(reconciledFutureCharge.GetID(), stableFutureCharge.GetID())
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) TestSchedulingFutureReplacementRepairsReferenceBeforeShrinkingFlatFee() {
	ctx := s.testContext()
	startAt := s.mustParseTime("2024-01-01T00:00:00Z")
	editAt := s.mustParseTime("2024-01-10T00:00:00Z")
	syncUntil := s.mustParseTime("2024-01-15T00:00:00Z")

	clock.SetTime(startAt)
	defer clock.ResetTime()

	// Customer creates and synchronizes the subscription:
	//   subscription items:
	//   - v[0] $100 [Jan 1, infinity) (billed monthly)
	//   Charges:
	//   - v[0]/period[0] $100 [Jan 1, Feb 1)
	subscriptionView := s.createSubscriptionFromPlanAt(plan.CreatePlanInput{
		NamespacedModel: models.NamespacedModel{Namespace: s.Namespace},
		Plan: productcatalog.Plan{
			PlanMeta: productcatalog.PlanMeta{
				Name:           "Credits Only Flat Fee Reference And Shrink",
				Key:            "credits-only-flat-fee-reference-and-shrink",
				Version:        1,
				Currency:       currencies.NewCurrencyReference(currencyx.Code(currency.USD)),
				SettlementMode: productcatalog.CreditOnlySettlementMode,
				BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
				ProRatingConfig: productcatalog.ProRatingConfig{
					Enabled: true,
					Mode:    productcatalog.ProRatingModeProratePrices,
				},
			},
			Phases: []productcatalog.Phase{{
				PhaseMeta: s.phaseMeta("default", ""),
				RateCards: productcatalog.RateCards{
					&productcatalog.FlatFeeRateCard{
						RateCardMeta: productcatalog.RateCardMeta{
							Name: "flat-fee",
							Key:  "flat-fee",
							Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
								Amount:      alpacadecimal.NewFromInt(100),
								PaymentTerm: productcatalog.InAdvancePaymentTerm,
							}),
						},
						BillingCadence: lo.ToPtr(datetime.MustParseDuration(s.T(), "P1M")),
					},
				},
			}},
		},
	}, startAt)
	originalItemID := subscriptionView.Phases[0].ItemsByKey["flat-fee"][0].SubscriptionItem.ID
	s.Require().NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, syncUntil))

	childID := recurringLineMatcher{
		PhaseKey:  "default",
		ItemKey:   "flat-fee",
		Version:   0,
		PeriodMin: 0,
		PeriodMax: 0,
	}.ChildIDs(subscriptionView.Subscription.ID)[0]
	initialCharges, err := s.Charges.ListCharges(ctx, charges.ListChargesInput{
		Namespace:      s.Namespace,
		SubscriptionID: filter.NewULIDIn(subscriptionView.Subscription.ID),
		ChargeTypes:    []chargesmeta.ChargeType{chargesmeta.ChargeTypeFlatFee},
	})
	s.Require().NoError(err)
	originalCharge, found := lo.Find(initialCharges.Items, func(charge charges.Charge) bool {
		uniqueReferenceID, err := charge.GetUniqueReferenceID()
		s.Require().NoError(err)

		return lo.FromPtr(uniqueReferenceID) == childID
	})
	s.Require().True(found)

	// Customer replaces the item inside the current billing period:
	//   subscription items:
	//   - v[0] $100 [Jan 1, Jan 10) (billed monthly); changing active_to recreates the item row
	//   - v[1] $200 [Jan 10, infinity) (billed monthly)
	//   Charges:
	//   - unchanged; v[0]/period[0] still covers [Jan 1, Feb 1) and references the archived item row
	clock.SetTime(editAt)
	scheduledView, err := s.SubscriptionWorkflowService.EditRunning(ctx, subscriptionView.Subscription.NamespacedID, []subscription.Patch{
		patch.PatchRemoveItem{PhaseKey: "default", ItemKey: "flat-fee"},
		subscriptionAddItem{
			PhaseKey: "default",
			ItemKey:  "flat-fee",
			Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
				Amount:      alpacadecimal.NewFromInt(200),
				PaymentTerm: productcatalog.InAdvancePaymentTerm,
			}),
			BillingCadence: lo.ToPtr(datetime.MustParseDuration(s.T(), "P1M")),
		}.AsPatch(),
	}, s.timingImmediate())
	s.Require().NoError(err)
	s.Require().Len(scheduledView.Phases[0].ItemsByKey["flat-fee"], 2)
	updatedOriginalItemID := scheduledView.Phases[0].ItemsByKey["flat-fee"][0].SubscriptionItem.ID
	s.NotEqual(originalItemID, updatedOriginalItemID)

	// Subscription sync:
	//   Charges:
	//   - v[0]/period[0] keeps its charge ID, references the recreated item, and shrinks to [Jan 1, Jan 10)
	s.Require().NoError(s.Service.SyncByID(ctx, scheduledView.Subscription.NamespacedID, syncUntil))
	reconciled, err := s.Charges.GetByID(ctx, charges.GetByIDInput{
		ChargeID: chargesmeta.ChargeID{Namespace: s.Namespace, ID: originalCharge.GetID()},
	})
	s.Require().NoError(err)
	reconciledCharge, err := reconciled.AsFlatFeeCharge()
	s.Require().NoError(err)
	s.Equal(timeutil.ClosedPeriod{From: startAt, To: editAt}, reconciledCharge.Intent.GetBaseIntent().ServicePeriod)
	s.Require().NotNil(reconciledCharge.Intent.GetSubscription())
	s.Equal(updatedOriginalItemID, reconciledCharge.Intent.GetSubscription().ItemID)

	// Repeating the same sync converges without another reference or period update.
	updatedAt := reconciledCharge.UpdatedAt
	s.Require().NoError(s.Service.SyncByID(ctx, scheduledView.Subscription.NamespacedID, syncUntil))
	stable, err := s.Charges.GetByID(ctx, charges.GetByIDInput{
		ChargeID: chargesmeta.ChargeID{Namespace: s.Namespace, ID: originalCharge.GetID()},
	})
	s.Require().NoError(err)
	stableCharge, err := stable.AsFlatFeeCharge()
	s.Require().NoError(err)
	s.Equal(updatedAt, stableCharge.UpdatedAt)
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) TestSchedulingFutureReplacementRepairsReferenceBeforeShrinkingUsageBased() {
	ctx := s.testContext()
	itemKey := s.APIRequestsTotalFeature.Key
	startAt := s.mustParseTime("2024-01-01T00:00:00Z")
	editAt := s.mustParseTime("2024-01-10T00:00:00Z")
	syncUntil := s.mustParseTime("2024-01-15T00:00:00Z")

	clock.SetTime(startAt)
	defer clock.ResetTime()

	// The streaming mock requires a registered event even for a meter with zero usage.
	s.MockStreamingConnector.AddSimpleEvent(*s.APIRequestsTotalFeature.MeterSlug, 0, startAt)

	// Given a customer-created monthly usage item and its first charge:
	//   subscription items:
	//   - v[0] $1/unit [Jan 1, infinity) (billed monthly)
	//   Charges:
	//   - v[0]/period[0] $1/unit [Jan 1, Feb 1)
	subscriptionView := s.createSubscriptionFromPlanAt(plan.CreatePlanInput{
		NamespacedModel: models.NamespacedModel{Namespace: s.Namespace},
		Plan: productcatalog.Plan{
			PlanMeta: productcatalog.PlanMeta{
				Name:           "Credits Only Usage Reference And Shrink",
				Key:            "credits-only-usage-reference-and-shrink",
				Version:        1,
				Currency:       currencies.NewCurrencyReference(currencyx.Code(currency.USD)),
				SettlementMode: productcatalog.CreditOnlySettlementMode,
				BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
			},
			Phases: []productcatalog.Phase{{
				PhaseMeta: s.phaseMeta("default", ""),
				RateCards: productcatalog.RateCards{
					&productcatalog.UsageBasedRateCard{
						RateCardMeta: productcatalog.RateCardMeta{
							Name:    "usage",
							Key:     itemKey,
							Feature: productcatalog.NewFeatureReference(lo.ToPtr(s.APIRequestsTotalFeature.ID), lo.ToPtr(s.APIRequestsTotalFeature.Key)),
							Price:   productcatalog.NewPriceFrom(productcatalog.UnitPrice{Amount: alpacadecimal.NewFromInt(1)}),
						},
						BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
					},
				},
			}},
		},
	}, startAt)
	originalItemID := subscriptionView.Phases[0].ItemsByKey[itemKey][0].SubscriptionItem.ID
	s.Require().NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, syncUntil))

	childID := recurringLineMatcher{
		PhaseKey: "default", ItemKey: itemKey, Version: 0, PeriodMin: 0, PeriodMax: 0,
	}.ChildIDs(subscriptionView.Subscription.ID)[0]
	initialCharges, err := s.Charges.ListCharges(ctx, charges.ListChargesInput{
		Namespace:      s.Namespace,
		SubscriptionID: filter.NewULIDIn(subscriptionView.Subscription.ID),
		ChargeTypes:    []chargesmeta.ChargeType{chargesmeta.ChargeTypeUsageBased},
	})
	s.Require().NoError(err)
	originalCharge, found := lo.Find(initialCharges.Items, func(charge charges.Charge) bool {
		uniqueReferenceID, err := charge.GetUniqueReferenceID()
		s.Require().NoError(err)

		return lo.FromPtr(uniqueReferenceID) == childID
	})
	s.Require().True(found)

	// When the customer schedules a replacement inside the first billing period:
	//   subscription items:
	//   - v[0] $1/unit [Jan 1, Jan 10); its row is recreated with a new item ID
	//   - v[1] $2/unit [Jan 10, infinity)
	//   Charges:
	//   - unchanged until subscription sync runs
	clock.SetTime(editAt)
	scheduledView, err := s.SubscriptionWorkflowService.EditRunning(ctx, subscriptionView.Subscription.NamespacedID, []subscription.Patch{
		patch.PatchRemoveItem{PhaseKey: "default", ItemKey: itemKey},
		subscriptionAddItem{
			PhaseKey:       "default",
			ItemKey:        itemKey,
			Price:          productcatalog.NewPriceFrom(productcatalog.UnitPrice{Amount: alpacadecimal.NewFromInt(2)}),
			BillingCadence: lo.ToPtr(datetime.MustParseDuration(s.T(), "P1M")),
			FeatureKey:     s.APIRequestsTotalFeature.Key,
		}.AsPatch(),
	}, s.timingImmediate())
	s.Require().NoError(err)
	s.Require().Len(scheduledView.Phases[0].ItemsByKey[itemKey], 2)
	updatedOriginalItemID := scheduledView.Phases[0].ItemsByKey[itemKey][0].SubscriptionItem.ID
	s.NotEqual(originalItemID, updatedOriginalItemID)

	// Then sync keeps v[0]'s charge ID while repairing its reference and shrinking it:
	//   Charges:
	//   - v[0]/period[0] $1/unit [Jan 1, Jan 10), referencing the recreated item row
	s.Require().NoError(s.Service.SyncByID(ctx, scheduledView.Subscription.NamespacedID, syncUntil))
	reconciled, err := s.Charges.GetByID(ctx, charges.GetByIDInput{ChargeID: chargesmeta.ChargeID{Namespace: s.Namespace, ID: originalCharge.GetID()}})
	s.Require().NoError(err)
	reconciledChargeUnion, err := reconciled.AsUsageBasedCharge()
	s.Require().NoError(err)
	reconciledCharge, err := reconciledChargeUnion.AsCreditsOnly()
	s.Require().NoError(err)
	s.Equal(timeutil.ClosedPeriod{From: startAt, To: editAt}, reconciledCharge.Intent.GetBaseIntent().ServicePeriod)
	s.Require().NotNil(reconciledCharge.Intent.GetSubscription())
	s.Equal(updatedOriginalItemID, reconciledCharge.Intent.GetSubscription().ItemID)

	// Repeating the sync makes no further charge update.
	updatedAt := reconciledCharge.UpdatedAt
	s.Require().NoError(s.Service.SyncByID(ctx, scheduledView.Subscription.NamespacedID, syncUntil))
	stable, err := s.Charges.GetByID(ctx, charges.GetByIDInput{ChargeID: chargesmeta.ChargeID{Namespace: s.Namespace, ID: originalCharge.GetID()}})
	s.Require().NoError(err)
	stableChargeUnion, err := stable.AsUsageBasedCharge()
	s.Require().NoError(err)
	stableCharge, err := stableChargeUnion.AsCreditsOnly()
	s.Require().NoError(err)
	s.Equal(updatedAt, stableCharge.UpdatedAt)
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) TestRecreatingFuturePhaseRepairsChargeSubscriptionReferences() {
	ctx := s.testContext()
	startAt := s.mustParseTime("2024-01-01T00:00:00Z")
	editAt := s.mustParseTime("2024-01-15T00:00:00Z")
	syncUntil := s.mustParseTime("2024-02-15T00:00:00Z")

	clock.SetTime(startAt)
	defer clock.ResetTime()

	// Customer creates the subscription:
	//   subscription phases:
	//   - first-phase [Jan 1, Feb 1)
	//   - second-phase [Feb 1, infinity)
	//   subscription items:
	//   - first-phase/v[0] $100 [Jan 1, Feb 1) (billed monthly)
	//   - second-phase/v[0] $200 [Feb 1, infinity) (billed monthly)
	//   Charges:
	//   - none until asynchronous subscription sync runs
	subscriptionView := s.createSubscriptionFromPlanAt(plan.CreatePlanInput{
		NamespacedModel: models.NamespacedModel{Namespace: s.Namespace},
		Plan: productcatalog.Plan{
			PlanMeta: productcatalog.PlanMeta{
				Name:           "Credits Only Recreated Future Phase",
				Key:            "credits-only-recreated-future-phase",
				Version:        1,
				Currency:       currencies.NewCurrencyReference(currencyx.Code(currency.USD)),
				SettlementMode: productcatalog.CreditOnlySettlementMode,
				BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
				ProRatingConfig: productcatalog.ProRatingConfig{
					Enabled: true,
					Mode:    productcatalog.ProRatingModeProratePrices,
				},
			},
			Phases: []productcatalog.Phase{
				{
					PhaseMeta: s.phaseMeta("first-phase", "P1M"),
					RateCards: productcatalog.RateCards{
						&productcatalog.FlatFeeRateCard{
							RateCardMeta: productcatalog.RateCardMeta{
								Name: "flat-fee",
								Key:  "flat-fee",
								Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
									Amount:      alpacadecimal.NewFromInt(100),
									PaymentTerm: productcatalog.InAdvancePaymentTerm,
								}),
							},
							BillingCadence: lo.ToPtr(datetime.MustParseDuration(s.T(), "P1M")),
						},
					},
				},
				{
					PhaseMeta: s.phaseMeta("second-phase", ""),
					RateCards: productcatalog.RateCards{
						&productcatalog.FlatFeeRateCard{
							RateCardMeta: productcatalog.RateCardMeta{
								Name: "flat-fee",
								Key:  "flat-fee",
								Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
									Amount:      alpacadecimal.NewFromInt(200),
									PaymentTerm: productcatalog.InAdvancePaymentTerm,
								}),
							},
							BillingCadence: lo.ToPtr(datetime.MustParseDuration(s.T(), "P1M")),
						},
					},
				},
			},
		},
	}, startAt)

	originalSecondPhase := s.getPhaseByKey(s.T(), subscriptionView, "second-phase")
	s.Require().Len(originalSecondPhase.ItemsByKey["flat-fee"], 1)
	originalSecondPhaseID := originalSecondPhase.SubscriptionPhase.ID
	originalSecondItemID := originalSecondPhase.ItemsByKey["flat-fee"][0].SubscriptionItem.ID

	// Subscription sync provisions the current view through the February billing period:
	//   subscription phases:
	//   - unchanged
	//   subscription items:
	//   - unchanged
	//   Charges:
	//   - first-phase/v[0]/period[0] $100 [Jan 1, Feb 1)
	//   - second-phase/v[0]/period[0] $200 [Feb 1, Mar 1), referencing the original second-phase and item rows
	s.Require().NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, syncUntil))

	secondPhaseChildID := recurringLineMatcher{
		PhaseKey:  "second-phase",
		ItemKey:   "flat-fee",
		Version:   0,
		PeriodMin: 0,
		PeriodMax: 0,
	}.ChildIDs(subscriptionView.Subscription.ID)[0]

	provisioned, err := s.Charges.ListCharges(ctx, charges.ListChargesInput{
		Namespace:      s.Namespace,
		SubscriptionID: filter.NewULIDIn(subscriptionView.Subscription.ID),
		ChargeTypes:    []chargesmeta.ChargeType{chargesmeta.ChargeTypeFlatFee},
	})
	s.Require().NoError(err)

	var originalCharge flatfee.Charge
	for _, charge := range provisioned.Items {
		flatFeeCharge, err := charge.AsFlatFeeCharge()
		s.Require().NoError(err)
		if lo.FromPtr(flatFeeCharge.Intent.GetUniqueReferenceID()) == secondPhaseChildID {
			originalCharge = flatFeeCharge
			break
		}
	}

	s.Require().NotEmpty(originalCharge.ID)
	s.Require().NotNil(originalCharge.Intent.GetSubscription())
	s.Equal(originalSecondPhaseID, originalCharge.Intent.GetSubscription().PhaseID)
	s.Equal(originalSecondItemID, originalCharge.Intent.GetSubscription().ItemID)

	// Customer removes the future phase:
	//   subscription phases:
	//   - first-phase [Jan 1, infinity)
	//   - the original second-phase row is archived
	//   subscription items:
	//   - first-phase/v[0] $100 [Jan 1, infinity) (billed monthly)
	//   - the original second-phase/v[0] item row is archived
	//   Charges:
	//   - unchanged; second-phase/v[0]/period[0] still references the archived phase and item rows
	clock.SetTime(editAt)
	withoutSecondPhase, err := s.SubscriptionWorkflowService.EditRunning(ctx, subscriptionView.Subscription.NamespacedID, []subscription.Patch{
		patch.PatchRemovePhase{
			PhaseKey: "second-phase",
			RemoveInput: subscription.RemoveSubscriptionPhaseInput{
				Shift: subscription.RemoveSubscriptionPhaseShiftPrev,
			},
		},
	}, s.timingImmediate())
	s.Require().NoError(err)
	s.Require().Len(withoutSecondPhase.Phases, 1)

	// Customer recreates the same future phase and item before subscription sync runs:
	//   subscription phases:
	//   - first-phase [Jan 1, Feb 1)
	//   - second-phase [Feb 1, infinity); same key and timing, but a new physical phase ID
	//   subscription items:
	//   - first-phase/v[0] $100 [Jan 1, Feb 1) (billed monthly)
	//   - second-phase/v[0] $200 [Feb 1, infinity) (billed monthly); same billing intent, but a new physical item ID
	//   Charges:
	//   - unchanged; second-phase/v[0]/period[0] still references the archived phase and item rows
	recreatedView, err := s.SubscriptionWorkflowService.EditRunning(ctx, subscriptionView.Subscription.NamespacedID, []subscription.Patch{
		patch.PatchAddPhase{
			PhaseKey: "second-phase",
			CreateInput: subscription.CreateSubscriptionPhaseInput{
				CreateSubscriptionPhasePlanInput: subscription.CreateSubscriptionPhasePlanInput{
					PhaseKey:   "second-phase",
					Name:       "second-phase",
					StartAfter: datetime.MustParseDuration(s.T(), "P1M"),
				},
			},
		},
		subscriptionAddItem{
			PhaseKey: "second-phase",
			ItemKey:  "flat-fee",
			Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
				Amount:      alpacadecimal.NewFromInt(200),
				PaymentTerm: productcatalog.InAdvancePaymentTerm,
			}),
			BillingCadence: lo.ToPtr(datetime.MustParseDuration(s.T(), "P1M")),
		}.AsPatch(),
	}, s.timingImmediate())
	s.Require().NoError(err)

	recreatedSecondPhase := s.getPhaseByKey(s.T(), recreatedView, "second-phase")
	s.Require().Len(recreatedSecondPhase.ItemsByKey["flat-fee"], 1)
	recreatedSecondPhaseID := recreatedSecondPhase.SubscriptionPhase.ID
	recreatedSecondItemID := recreatedSecondPhase.ItemsByKey["flat-fee"][0].SubscriptionItem.ID
	s.NotEqual(originalSecondPhaseID, recreatedSecondPhaseID)
	s.NotEqual(originalSecondItemID, recreatedSecondItemID)

	// Subscription sync:
	//   subscription phases:
	//   - expected: recognize second-phase as the same billing intent despite its new physical ID
	//   subscription items:
	//   - expected: recognize second-phase/v[0] as the same billing intent despite its new physical ID
	//   Charges:
	//   - expected: keep the existing charge and repair both subscription references
	s.Require().NoError(s.Service.SyncByID(ctx, recreatedView.Subscription.NamespacedID, syncUntil))

	reconciled, err := s.Charges.ListCharges(ctx, charges.ListChargesInput{
		Namespace:      s.Namespace,
		SubscriptionID: filter.NewULIDIn(subscriptionView.Subscription.ID),
		ChargeTypes:    []chargesmeta.ChargeType{chargesmeta.ChargeTypeFlatFee},
	})
	s.Require().NoError(err)

	var reconciledCharge flatfee.Charge
	for _, charge := range reconciled.Items {
		flatFeeCharge, err := charge.AsFlatFeeCharge()
		s.Require().NoError(err)
		if lo.FromPtr(flatFeeCharge.Intent.GetUniqueReferenceID()) == secondPhaseChildID {
			reconciledCharge = flatFeeCharge
			break
		}
	}

	s.Require().NotEmpty(reconciledCharge.ID)
	s.Equal(originalCharge.ID, reconciledCharge.ID)
	s.Require().NotNil(reconciledCharge.Intent.GetSubscription())
	s.Equal(recreatedSecondPhaseID, reconciledCharge.Intent.GetSubscription().PhaseID)
	s.Equal(recreatedSecondItemID, reconciledCharge.Intent.GetSubscription().ItemID)

	// Repeating the same sync converges without replacing the repaired charge.
	s.Require().NoError(s.Service.SyncByID(ctx, recreatedView.Subscription.NamespacedID, syncUntil))
	stable, err := s.Charges.GetByID(ctx, charges.GetByIDInput{ChargeID: originalCharge.GetChargeID()})
	s.Require().NoError(err)
	stableCharge, err := stable.AsFlatFeeCharge()
	s.Require().NoError(err)
	s.Require().NotNil(stableCharge.Intent.GetSubscription())
	s.Equal(originalCharge.ID, stableCharge.ID)
	s.Equal(recreatedSecondPhaseID, stableCharge.Intent.GetSubscription().PhaseID)
	s.Equal(recreatedSecondItemID, stableCharge.Intent.GetSubscription().ItemID)
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) TestCustomCurrencyFlatFeeProvisioning() {
	// given:
	// - a credit-only subscription whose flat fee is denominated in a managed custom currency
	// - an event-carried view whose runtime-only currency definition was removed by serialization
	// when:
	// - subscription sync reconciles that view
	// then:
	// - it reloads the authoritative currency snapshot and creates custom-currency charges
	ctx := s.testContext()
	setupAt := s.mustParseTime("2024-01-01T00:00:00Z")
	startAt := s.mustParseTime("2024-02-01T00:00:00Z")
	syncUntil := s.mustParseTime("2024-02-15T00:00:00Z")

	clock.SetTime(setupAt)
	defer clock.ResetTime()

	currencyAdapter, err := currencyadapter.New(currencyadapter.Config{Client: s.DBClient})
	s.NoError(err)
	currencyService, err := currencyservice.New(currencyAdapter)
	s.NoError(err)
	customCurrency, err := currencyService.CreateCurrency(ctx, currencies.CreateCurrencyInput{
		Namespace: s.Namespace,
		CurrencyDetails: currencyx.CurrencyDetails{
			Code:               "CREDITS",
			Name:               "Credits",
			Symbol:             "CR",
			Precision:          0,
			DecimalMark:        ".",
			ThousandsSeparator: ",",
		},
	})
	s.NoError(err)

	subscriptionView := s.createSubscriptionFromPlanAt(plan.CreatePlanInput{
		NamespacedModel: models.NamespacedModel{Namespace: s.Namespace},
		Plan: productcatalog.Plan{
			PlanMeta: productcatalog.PlanMeta{
				Name:           "Custom Currency Credits Only",
				Key:            "custom-currency-credits-only",
				Version:        1,
				Currency:       customCurrency.Reference(),
				SettlementMode: productcatalog.CreditOnlySettlementMode,
				BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
			},
			Phases: []productcatalog.Phase{{
				PhaseMeta: s.phaseMeta("first-phase", ""),
				RateCards: productcatalog.RateCards{
					&productcatalog.FlatFeeRateCard{
						RateCardMeta: productcatalog.RateCardMeta{
							Name: "flat-fee",
							Key:  "flat-fee",
							Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
								Amount:      alpacadecimal.NewFromInt(25),
								PaymentTerm: productcatalog.InAdvancePaymentTerm,
							}),
						},
						BillingCadence: lo.ToPtr(datetime.MustParseDuration(s.T(), "P1M")),
					},
				},
			}},
		},
	}, startAt)

	serialized, err := json.Marshal(subscriptionView)
	s.NoError(err)
	var eventView subscription.SubscriptionView
	s.NoError(json.Unmarshal(serialized, &eventView))
	eventCurrency := eventView.Phases[0].ItemsByKey["flat-fee"][0].Spec.RateCard.AsMeta().Currency
	s.NotNil(eventCurrency)
	s.False(eventCurrency.IsResolved())

	s.NoError(s.Service.SyncByID(ctx, eventView.Subscription.NamespacedID, syncUntil))

	result, err := s.Charges.ListCharges(ctx, charges.ListChargesInput{
		Namespace:      s.Namespace,
		SubscriptionID: filter.NewULIDIn(subscriptionView.Subscription.ID),
		ChargeTypes:    []chargesmeta.ChargeType{chargesmeta.ChargeTypeFlatFee},
	})
	s.NoError(err)
	s.Len(result.Items, 2)
	for _, item := range result.Items {
		charge, err := item.AsFlatFeeCharge()
		s.NoError(err)
		s.True(charge.Intent.GetCurrency().IsCustom())
		s.Equal(customCurrency.ID, charge.Intent.GetCurrency().ID)
		s.Equal(customCurrency.GetCode(), charge.Intent.GetCurrency().GetCode())
		s.Nil(charge.Intent.GetCostBasisIntent())
	}
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) TestCreditsOnlyFlatFeeProvisioningAndReconciliation() {
	// Given:
	// - a subscription is created with credits_only settlement
	// - the subscription is single phase with a flat fee charge of $100
	//
	// When:
	// - the charge is provisioned for the next two billing cycles
	//
	// Then:
	// - two charges are created with matching properties and child unique reference IDs
	//
	// Given:
	// - the two expected charges already exist
	//
	// When:
	// - clock advances
	// - we reprovision the flat fees for the next two billing cycles
	//
	// Then:
	// - the existing charges remain unchanged
	ctx := s.testContext()
	setupAt := s.mustParseTime("2024-01-01T00:00:00Z")
	startAt := s.mustParseTime("2024-02-01T00:00:00Z")
	syncUntil := s.mustParseTime("2024-02-15T00:00:00Z")

	clock.SetTime(setupAt)
	defer clock.ResetTime()

	subscriptionView := s.createSubscriptionFromPlanAt(plan.CreatePlanInput{
		NamespacedModel: models.NamespacedModel{
			Namespace: s.Namespace,
		},
		Plan: productcatalog.Plan{
			PlanMeta: productcatalog.PlanMeta{
				Name:           "Credits Only Flat Fee",
				Key:            "credits-only-flat-fee",
				Version:        1,
				Currency:       currencies.NewCurrencyReference(currencyx.Code(currency.USD)),
				SettlementMode: productcatalog.CreditOnlySettlementMode,
				BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
				ProRatingConfig: productcatalog.ProRatingConfig{
					Enabled: true,
					Mode:    productcatalog.ProRatingModeProratePrices,
				},
			},
			Phases: []productcatalog.Phase{
				{
					PhaseMeta: s.phaseMeta("first-phase", ""),
					RateCards: productcatalog.RateCards{
						&productcatalog.FlatFeeRateCard{
							RateCardMeta: productcatalog.RateCardMeta{
								Name: "flat-fee",
								Key:  "flat-fee",
								Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
									Amount:      alpacadecimal.NewFromFloat(100),
									PaymentTerm: productcatalog.InAdvancePaymentTerm,
								}),
							},
							BillingCadence: lo.ToPtr(datetime.MustParseDuration(s.T(), "P1M")),
						},
					},
				},
			},
		},
	}, startAt)
	timeline := timeutil.NewSimpleTimeline([]time.Time{
		s.mustParseTime("2024-02-01T00:00:00Z"),
		s.mustParseTime("2024-03-01T00:00:00Z"),
		s.mustParseTime("2024-04-01T00:00:00Z"),
	})
	periods := timeline.GetClosedPeriods()
	invoiceAt := timeline.GetTimes()[:len(timeline.GetTimes())-1]

	expectedCharges := []expectedFlatFeeCharge{
		{
			ChildUniqueReferenceIDs: recurringLineMatcher{
				PhaseKey:  "first-phase",
				ItemKey:   "flat-fee",
				Version:   0,
				PeriodMin: 0,
				PeriodMax: 1,
			}.ChildIDs(subscriptionView.Subscription.ID),
			ServicePeriods:     periods,
			FullServicePeriods: periods,
			BillingPeriods:     periods,
			InvoiceAt:          invoiceAt,
		},
	}

	var initialCharges []flatfee.Charge

	s.Run("provisions the next two billing cycles", func() {
		// When we provision the next two billing cycles.
		s.NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, syncUntil))

		// Then two matching flat fee charges are created.
		initialCharges = s.expectCreditsOnlyFlatFeeCharges(ctx, subscriptionView.Subscription.ID, expectedCharges)
	})

	s.Run("reconciliation leaves charges unchanged", func() {
		// Given the two charges already exist.
		initialUpdatedAtByID := lo.SliceToMap(initialCharges, func(charge flatfee.Charge) (string, time.Time) {
			return charge.ID, charge.UpdatedAt
		})

		// When the clock advances and we re-provision the same next two billing cycles.
		clock.SetTime(s.mustParseTime("2024-01-15T00:00:00Z"))
		s.NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, syncUntil))

		// Then the existing charges are unchanged.
		reconciledCharges := s.expectCreditsOnlyFlatFeeCharges(ctx, subscriptionView.Subscription.ID, expectedCharges)
		s.Len(reconciledCharges, len(initialCharges))

		for _, charge := range reconciledCharges {
			updatedAt, ok := initialUpdatedAtByID[charge.ID]
			s.Truef(ok, "unexpected charge %s after reconciliation", charge.ID)
			s.Equal(updatedAt, charge.UpdatedAt, "charge %s should not have been updated", charge.ID)
		}
	})
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) TestCreditsOnlyFlatFeeCancellationAtPeriodBoundary() {
	// Given:
	// - a subscription is created with credits_only settlement
	// - the subscription is single phase with a flat fee charge of $100
	//
	// When:
	// - the charge is provisioned for the next two billing cycles
	//
	// Then:
	// - two charges are created with matching properties and child unique reference IDs
	//
	// Given:
	// - the previous two flat fees exist
	//
	// When:
	// - the subscription is canceled at the end of the first period exactly
	//
	// Then:
	// - the second flat fee charge is deleted
	ctx := s.testContext()
	setupAt := s.mustParseTime("2024-01-01T00:00:00Z")
	startAt := s.mustParseTime("2024-02-01T00:00:00Z")
	syncUntil := s.mustParseTime("2024-02-15T00:00:00Z")

	clock.SetTime(setupAt)
	defer clock.ResetTime()

	subscriptionView := s.createSubscriptionFromPlanAt(plan.CreatePlanInput{
		NamespacedModel: models.NamespacedModel{
			Namespace: s.Namespace,
		},
		Plan: productcatalog.Plan{
			PlanMeta: productcatalog.PlanMeta{
				Name:           "Credits Only Flat Fee",
				Key:            "credits-only-flat-fee",
				Version:        1,
				Currency:       currencies.NewCurrencyReference(currencyx.Code(currency.USD)),
				SettlementMode: productcatalog.CreditOnlySettlementMode,
				BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
				ProRatingConfig: productcatalog.ProRatingConfig{
					Enabled: true,
					Mode:    productcatalog.ProRatingModeProratePrices,
				},
			},
			Phases: []productcatalog.Phase{
				{
					PhaseMeta: s.phaseMeta("first-phase", ""),
					RateCards: productcatalog.RateCards{
						&productcatalog.FlatFeeRateCard{
							RateCardMeta: productcatalog.RateCardMeta{
								Name: "flat-fee",
								Key:  "flat-fee",
								Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
									Amount:      alpacadecimal.NewFromFloat(100),
									PaymentTerm: productcatalog.InAdvancePaymentTerm,
								}),
							},
							BillingCadence: lo.ToPtr(datetime.MustParseDuration(s.T(), "P1M")),
						},
					},
				},
			},
		},
	}, startAt)
	timeline := timeutil.NewSimpleTimeline([]time.Time{
		s.mustParseTime("2024-02-01T00:00:00Z"),
		s.mustParseTime("2024-03-01T00:00:00Z"),
		s.mustParseTime("2024-04-01T00:00:00Z"),
	})
	periods := timeline.GetClosedPeriods()
	invoiceAt := timeline.GetTimes()[:len(timeline.GetTimes())-1]

	expectedCharges := []expectedFlatFeeCharge{
		{
			ChildUniqueReferenceIDs: recurringLineMatcher{
				PhaseKey:  "first-phase",
				ItemKey:   "flat-fee",
				Version:   0,
				PeriodMin: 0,
				PeriodMax: 1,
			}.ChildIDs(subscriptionView.Subscription.ID),
			ServicePeriods:     periods,
			FullServicePeriods: periods,
			BillingPeriods:     periods,
			InvoiceAt:          invoiceAt,
		},
	}

	var originalSecondPeriodCharge flatfee.Charge

	s.Run("provisions the next two billing cycles", func() {
		s.NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, syncUntil, subscriptionsync.WithInvoicePendingLines()))
		provisionedCharges := s.expectCreditsOnlyFlatFeeCharges(ctx, subscriptionView.Subscription.ID, expectedCharges)
		s.Len(provisionedCharges, 2)

		originalSecondPeriodCharge = provisionedCharges[1]
		s.Equal(expectedCharges[0].ChildUniqueReferenceIDs[1], lo.FromPtr(originalSecondPeriodCharge.Intent.GetUniqueReferenceID()))
	})

	s.Run("canceling at the first period boundary deletes the second flat fee", func() {
		cancelAt := s.mustParseTime("2024-03-01T00:00:00Z")
		clock.SetTime(cancelAt)

		subscriptionModel, err := s.SubscriptionService.Cancel(ctx, subscriptionView.Subscription.NamespacedID, subscription.Timing{
			Custom: lo.ToPtr(cancelAt),
		})
		s.NoError(err)

		subscriptionView, err = s.SubscriptionService.GetView(ctx, subscriptionModel.NamespacedID)
		s.NoError(err)

		s.NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, syncUntil))

		remainingCharges := s.expectCreditsOnlyFlatFeeCharges(ctx, subscriptionView.Subscription.ID, []expectedFlatFeeCharge{
			expectedCharges[0].Indexes(0),
		})
		s.Len(remainingCharges, 1)

		deletedChargeRes, err := s.Charges.GetByID(ctx, charges.GetByIDInput{
			ChargeID: chargesmeta.ChargeID{
				Namespace: s.Namespace,
				ID:        originalSecondPeriodCharge.ID,
			},
		})
		s.NoError(err)

		deletedCharge, err := deletedChargeRes.AsFlatFeeCharge()
		s.NoError(err)
		s.Equal(flatfee.StatusDeleted, deletedCharge.Status)
		s.NotNil(deletedCharge.DeletedAt)
		s.Equal(expectedCharges[0].ChildUniqueReferenceIDs[1], lo.FromPtr(deletedCharge.Intent.GetUniqueReferenceID()))
	})
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) TestCreditsOnlyFlatFeeMidPeriodCancellation() {
	// Given:
	// - a subscription is created with credits_only settlement
	// - the subscription is single phase with a flat fee charge of $100
	//
	// When:
	// - the charge is provisioned for the current and next billing cycle
	//
	// Then:
	// - two charges are created with matching properties and child unique reference IDs
	//
	// Given:
	// - the subscription is canceled mid-period
	//
	// When:
	// - the subscription is synchronized again past the cancellation timestamp
	//
	// Then:
	// - the current period charge is shrunk and prorated
	// - the future period charge is deleted
	ctx := s.testContext()
	setupAt := s.mustParseTime("2024-01-01T00:00:00Z")
	startAt := s.mustParseTime("2024-02-01T00:00:00Z")
	initialSyncUntil := s.mustParseTime("2024-02-15T00:00:00Z")
	cancelAt := s.mustParseTime("2024-02-16T00:00:00Z")
	resyncUntil := s.mustParseTime("2024-03-01T00:00:00Z")

	clock.SetTime(setupAt)
	defer clock.ResetTime()

	subscriptionView := s.createSubscriptionFromPlanAt(plan.CreatePlanInput{
		NamespacedModel: models.NamespacedModel{
			Namespace: s.Namespace,
		},
		Plan: productcatalog.Plan{
			PlanMeta: productcatalog.PlanMeta{
				Name:           "Credits Only Flat Fee Mid Period Cancellation",
				Key:            "credits-only-flat-fee-mid-period-cancellation",
				Version:        1,
				Currency:       currencies.NewCurrencyReference(currencyx.Code(currency.USD)),
				SettlementMode: productcatalog.CreditOnlySettlementMode,
				BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
				ProRatingConfig: productcatalog.ProRatingConfig{
					Enabled: true,
					Mode:    productcatalog.ProRatingModeProratePrices,
				},
			},
			Phases: []productcatalog.Phase{
				{
					PhaseMeta: s.phaseMeta("first-phase", ""),
					RateCards: productcatalog.RateCards{
						&productcatalog.FlatFeeRateCard{
							RateCardMeta: productcatalog.RateCardMeta{
								Name: "flat-fee",
								Key:  "flat-fee",
								Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
									Amount:      alpacadecimal.NewFromFloat(100),
									PaymentTerm: productcatalog.InAdvancePaymentTerm,
								}),
							},
							BillingCadence: lo.ToPtr(datetime.MustParseDuration(s.T(), "P1M")),
						},
					},
				},
			},
		},
	}, startAt)
	timeline := timeutil.NewSimpleTimeline([]time.Time{
		s.mustParseTime("2024-02-01T00:00:00Z"),
		s.mustParseTime("2024-03-01T00:00:00Z"),
		s.mustParseTime("2024-04-01T00:00:00Z"),
	})
	periods := timeline.GetClosedPeriods()
	invoiceAt := timeline.GetTimes()[:len(timeline.GetTimes())-1]

	expectedCharges := []expectedFlatFeeCharge{
		{
			ChildUniqueReferenceIDs: recurringLineMatcher{
				PhaseKey:  "first-phase",
				ItemKey:   "flat-fee",
				Version:   0,
				PeriodMin: 0,
				PeriodMax: 1,
			}.ChildIDs(subscriptionView.Subscription.ID),
			ServicePeriods:     periods,
			FullServicePeriods: periods,
			BillingPeriods:     periods,
			InvoiceAt:          invoiceAt,
		},
	}

	var originalFirstPeriodCharge flatfee.Charge
	var originalSecondPeriodCharge flatfee.Charge

	s.Run("provisions the current and next billing cycle", func() {
		s.NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, initialSyncUntil))

		provisionedCharges := s.expectCreditsOnlyFlatFeeCharges(ctx, subscriptionView.Subscription.ID, expectedCharges)
		s.Len(provisionedCharges, 2)

		originalFirstPeriodCharge = provisionedCharges[0]
		originalSecondPeriodCharge = provisionedCharges[1]
	})

	s.Run("canceling mid-period shrinks the current charge and deletes the future one", func() {
		clock.FreezeTime(cancelAt)
		defer clock.UnFreeze()

		subscriptionModel, err := s.SubscriptionService.Cancel(ctx, subscriptionView.Subscription.NamespacedID, subscription.Timing{
			Enum: lo.ToPtr(subscription.TimingImmediate),
		})
		s.NoError(err)

		subscriptionView, err = s.SubscriptionService.GetView(ctx, subscriptionModel.NamespacedID)
		s.NoError(err)

		s.NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, resyncUntil))

		remainingCharges := s.expectCreditsOnlyFlatFeeCharges(ctx, subscriptionView.Subscription.ID, []expectedFlatFeeCharge{
			{
				ChildUniqueReferenceIDs: []string{expectedCharges[0].ChildUniqueReferenceIDs[0]},
				ServicePeriods: []timeutil.ClosedPeriod{
					{
						From: periods[0].From,
						To:   cancelAt,
					},
				},
				FullServicePeriods: []timeutil.ClosedPeriod{periods[0]},
				BillingPeriods: []timeutil.ClosedPeriod{
					{
						From: periods[0].From,
						To:   cancelAt,
					},
				},
				InvoiceAt:             []time.Time{invoiceAt[0]},
				AmountBeforeProration: []alpacadecimal.Decimal{alpacadecimal.NewFromFloat(100)},
				AmountAfterProration:  []alpacadecimal.Decimal{alpacadecimal.NewFromFloat(51.72)},
			},
		})
		s.Len(remainingCharges, 1)
		s.Equal(originalFirstPeriodCharge.ID, remainingCharges[0].ID)

		deletedChargeRes, err := s.Charges.GetByID(ctx, charges.GetByIDInput{
			ChargeID: chargesmeta.ChargeID{
				Namespace: s.Namespace,
				ID:        originalSecondPeriodCharge.ID,
			},
		})
		s.NoError(err)

		deletedCharge, err := deletedChargeRes.AsFlatFeeCharge()
		s.NoError(err)
		s.Equal(flatfee.StatusDeleted, deletedCharge.Status)
		s.NotNil(deletedCharge.DeletedAt)
		s.Equal(expectedCharges[0].ChildUniqueReferenceIDs[1], lo.FromPtr(deletedCharge.Intent.GetUniqueReferenceID()))
	})
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) TestCreditsOnlyUsageBasedProvisioningAndReconciliation() {
	// Given:
	// - a subscription is created with credits_only settlement
	// - the subscription is single phase with a usage based charge priced at $1 per usage
	//
	// When:
	// - the charge is provisioned for the next two billing cycles
	//
	// Then:
	// - two charges are created with matching properties and child unique reference IDs
	//
	// Given:
	// - the two expected charges already exist
	//
	// When:
	// - clock advances
	// - we reprovision the usage based charges for the next two billing cycles
	//
	// Then:
	// - the existing charges remain unchanged
	ctx := s.testContext()
	setupAt := s.mustParseTime("2024-01-01T00:00:00Z")
	startAt := s.mustParseTime("2024-02-01T00:00:00Z")
	syncUntil := s.mustParseTime("2024-02-01T00:00:00Z")

	clock.SetTime(setupAt)
	defer clock.ResetTime()

	unitPrice := productcatalog.NewPriceFrom(productcatalog.UnitPrice{
		Amount: alpacadecimal.NewFromFloat(1),
	})

	subscriptionView := s.createSubscriptionFromPlanAt(plan.CreatePlanInput{
		NamespacedModel: models.NamespacedModel{
			Namespace: s.Namespace,
		},
		Plan: productcatalog.Plan{
			PlanMeta: productcatalog.PlanMeta{
				Name:           "Credits Only Usage Based",
				Key:            "credits-only-usage-based",
				Version:        1,
				Currency:       currencies.NewCurrencyReference(currencyx.Code(currency.USD)),
				SettlementMode: productcatalog.CreditOnlySettlementMode,
				BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
				ProRatingConfig: productcatalog.ProRatingConfig{
					Enabled: true,
					Mode:    productcatalog.ProRatingModeProratePrices,
				},
			},
			Phases: []productcatalog.Phase{
				{
					PhaseMeta: s.phaseMeta("first-phase", ""),
					RateCards: productcatalog.RateCards{
						&productcatalog.UsageBasedRateCard{
							RateCardMeta: productcatalog.RateCardMeta{
								Name:    s.APIRequestsTotalFeature.Key,
								Key:     s.APIRequestsTotalFeature.Key,
								Feature: productcatalog.NewFeatureReference(lo.ToPtr(s.APIRequestsTotalFeature.ID), lo.ToPtr(s.APIRequestsTotalFeature.Key)),
								Price:   unitPrice,
							},
							BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
						},
					},
				},
			},
		},
	}, startAt)
	timeline := timeutil.NewSimpleTimeline([]time.Time{
		s.mustParseTime("2024-02-01T00:00:00Z"),
		s.mustParseTime("2024-03-01T00:00:00Z"),
		s.mustParseTime("2024-04-01T00:00:00Z"),
	})
	periods := timeline.GetClosedPeriods()
	invoiceAt := timeline.GetTimes()[1:]

	expectedCharges := []expectedUsageBasedCharge{
		{
			ChildUniqueReferenceIDs: recurringLineMatcher{
				PhaseKey:  "first-phase",
				ItemKey:   s.APIRequestsTotalFeature.Key,
				Version:   0,
				PeriodMin: 0,
				PeriodMax: 1,
			}.ChildIDs(subscriptionView.Subscription.ID),
			ServicePeriods:     periods,
			FullServicePeriods: periods,
			BillingPeriods:     periods,
			InvoiceAt:          invoiceAt,
			FeatureKey:         s.APIRequestsTotalFeature.Key,
			Price:              *unitPrice,
		},
	}

	var initialCharges []usagebased.CreditsOnlyCharge

	s.Run("provisions the next two billing cycles", func() {
		s.NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, syncUntil))
		initialCharges = s.expectCreditsOnlyUsageBasedCharges(ctx, subscriptionView.Subscription.ID, expectedCharges)
	})

	s.Run("reconciliation leaves charges unchanged", func() {
		initialUpdatedAtByID := lo.SliceToMap(initialCharges, func(charge usagebased.CreditsOnlyCharge) (string, time.Time) {
			return charge.ID, charge.UpdatedAt
		})

		clock.SetTime(s.mustParseTime("2024-01-15T00:00:00Z"))
		s.NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, syncUntil))

		reconciledCharges := s.expectCreditsOnlyUsageBasedCharges(ctx, subscriptionView.Subscription.ID, expectedCharges)
		s.Len(reconciledCharges, len(initialCharges))

		for _, charge := range reconciledCharges {
			updatedAt, ok := initialUpdatedAtByID[charge.ID]
			s.Truef(ok, "unexpected charge %s after reconciliation", charge.ID)
			s.Equal(updatedAt, charge.UpdatedAt, "charge %s should not have been updated", charge.ID)
		}
	})
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) TestCreditsOnlyUsageBasedCancellationInCreatedStateDeletesCharge() {
	// Given:
	// - a subscription is created with credits_only settlement
	// - the subscription is single phase with a monthly usage based charge priced at $1 per usage
	// - the initial sync horizon provisions the first period charge in created state
	//
	// When:
	// - the subscription is canceled at the service period start
	// - the subscription is synchronized again
	//
	// Then:
	// - the created usage based charge is deleted
	// - no active usage based charges remain for the subscription
	ctx := s.testContext()
	setupAt := s.mustParseTime("2024-01-01T00:00:00Z")
	startAt := s.mustParseTime("2024-02-01T00:00:00Z")
	syncUntil := s.mustParseTime("2024-01-15T00:00:00Z")
	cancelAt := startAt

	clock.SetTime(setupAt)
	defer clock.ResetTime()

	unitPrice := productcatalog.NewPriceFrom(productcatalog.UnitPrice{
		Amount: alpacadecimal.NewFromFloat(1),
	})

	subscriptionView := s.createSubscriptionFromPlanAt(plan.CreatePlanInput{
		NamespacedModel: models.NamespacedModel{
			Namespace: s.Namespace,
		},
		Plan: productcatalog.Plan{
			PlanMeta: productcatalog.PlanMeta{
				Name:           "Credits Only Usage Based Created-State Cancellation",
				Key:            "credits-only-usage-based-created-state-cancellation",
				Version:        1,
				Currency:       currencies.NewCurrencyReference(currencyx.Code(currency.USD)),
				SettlementMode: productcatalog.CreditOnlySettlementMode,
				BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
				ProRatingConfig: productcatalog.ProRatingConfig{
					Enabled: true,
					Mode:    productcatalog.ProRatingModeProratePrices,
				},
			},
			Phases: []productcatalog.Phase{
				{
					PhaseMeta: s.phaseMeta("first-phase", ""),
					RateCards: productcatalog.RateCards{
						&productcatalog.UsageBasedRateCard{
							RateCardMeta: productcatalog.RateCardMeta{
								Name:    s.APIRequestsTotalFeature.Key,
								Key:     s.APIRequestsTotalFeature.Key,
								Feature: productcatalog.NewFeatureReference(lo.ToPtr(s.APIRequestsTotalFeature.ID), lo.ToPtr(s.APIRequestsTotalFeature.Key)),
								Price:   unitPrice,
							},
							BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
						},
					},
				},
			},
		},
	}, startAt)

	timeline := timeutil.NewSimpleTimeline([]time.Time{
		s.mustParseTime("2024-02-01T00:00:00Z"),
		s.mustParseTime("2024-03-01T00:00:00Z"),
	})
	periods := timeline.GetClosedPeriods()
	invoiceAt := timeline.GetTimes()[1:]

	expectedCharges := []expectedUsageBasedCharge{
		{
			ChildUniqueReferenceIDs: recurringLineMatcher{
				PhaseKey:  "first-phase",
				ItemKey:   s.APIRequestsTotalFeature.Key,
				Version:   0,
				PeriodMin: 0,
				PeriodMax: 0,
			}.ChildIDs(subscriptionView.Subscription.ID),
			ServicePeriods:     periods,
			FullServicePeriods: periods,
			BillingPeriods:     periods,
			InvoiceAt:          invoiceAt,
			FeatureKey:         s.APIRequestsTotalFeature.Key,
			Price:              *unitPrice,
		},
	}

	var originalCharge usagebased.CreditsOnlyCharge

	s.Run("provisions the charge in created state", func() {
		s.NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, syncUntil))
		provisionedCharges := s.expectCreditsOnlyUsageBasedCharges(ctx, subscriptionView.Subscription.ID, expectedCharges)
		s.Len(provisionedCharges, 1)
		originalCharge = provisionedCharges[0]
		s.Equal(usagebased.StatusCreated, originalCharge.Status)
	})

	s.Run("canceling at the service period start deletes the created charge", func() {
		clock.FreezeTime(cancelAt)
		defer clock.UnFreeze()

		subscriptionModel, err := s.SubscriptionService.Cancel(ctx, subscriptionView.Subscription.NamespacedID, subscription.Timing{
			Enum: lo.ToPtr(subscription.TimingImmediate),
		})
		s.NoError(err)

		subscriptionView, err = s.SubscriptionService.GetView(ctx, subscriptionModel.NamespacedID)
		s.NoError(err)

		s.NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, syncUntil))
		s.expectCreditsOnlyUsageBasedCharges(ctx, subscriptionView.Subscription.ID, nil)

		deletedChargeRes, err := s.Charges.GetByID(ctx, charges.GetByIDInput{
			ChargeID: chargesmeta.ChargeID{
				Namespace: s.Namespace,
				ID:        originalCharge.ID,
			},
		})
		s.NoError(err)

		deletedChargeUnion, err := deletedChargeRes.AsUsageBasedCharge()
		s.NoError(err)
		deletedCharge, err := deletedChargeUnion.AsCreditsOnly()
		s.NoError(err)
		s.Equal(usagebased.StatusDeleted, deletedCharge.Status)
		s.NotNil(deletedCharge.DeletedAt)
		s.Equal(expectedCharges[0].ChildUniqueReferenceIDs[0], lo.FromPtr(deletedCharge.Intent.GetUniqueReferenceID()))
	})
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) TestCreditsOnlyUsageBasedOverrideCanBeClearedAfterSubscriptionCancellation() {
	// given
	// - Subscription sync owns a future credit-only usage charge whose customer has set a complete override.
	// when:
	// - The subscription is canceled mid-period, sync shrinks the hidden source intent, and the override is cleared.
	// then:
	// - The override survives reconciliation until Clear exposes the latest shortened base.
	ctx := s.testContext()
	setupAt := s.mustParseTime("2024-01-01T00:00:00Z")
	startAt := s.mustParseTime("2024-02-01T00:00:00Z")
	syncUntil := s.mustParseTime("2024-01-15T00:00:00Z")
	cancelAt := s.mustParseTime("2024-02-15T00:00:00Z")
	clock.SetTime(setupAt)
	defer clock.ResetTime()

	var subscriptionView subscription.SubscriptionView
	var chargeID chargesmeta.ChargeID
	var overrideFields usagebased.IntentMutableFields

	s.Run("given a subscription-owned charge with a customer override", func() {
		// The streaming mock treats a meter without any registered events as
		// missing, while production meters can validly have zero usage.
		s.MockStreamingConnector.AddSimpleEvent(*s.APIRequestsTotalFeature.MeterSlug, 0, setupAt)

		unitPrice := productcatalog.NewPriceFrom(productcatalog.UnitPrice{
			Amount: alpacadecimal.NewFromFloat(1),
		})
		subscriptionView = s.createSubscriptionFromPlanAt(plan.CreatePlanInput{
			NamespacedModel: models.NamespacedModel{Namespace: s.Namespace},
			Plan: productcatalog.Plan{
				PlanMeta: productcatalog.PlanMeta{
					Name:           "Credits Only Usage Override",
					Key:            "credits-only-usage-override",
					Version:        1,
					Currency:       currencies.NewCurrencyReference(currencyx.Code(currency.USD)),
					SettlementMode: productcatalog.CreditOnlySettlementMode,
					BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
					ProRatingConfig: productcatalog.ProRatingConfig{
						Enabled: true,
						Mode:    productcatalog.ProRatingModeProratePrices,
					},
				},
				Phases: []productcatalog.Phase{{
					PhaseMeta: s.phaseMeta("first-phase", ""),
					RateCards: productcatalog.RateCards{
						&productcatalog.UsageBasedRateCard{
							RateCardMeta: productcatalog.RateCardMeta{
								Name:    s.APIRequestsTotalFeature.Key,
								Key:     s.APIRequestsTotalFeature.Key,
								Feature: productcatalog.NewFeatureReference(lo.ToPtr(s.APIRequestsTotalFeature.ID), lo.ToPtr(s.APIRequestsTotalFeature.Key)),
								Price:   unitPrice,
							},
							BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
						},
					},
				}},
			},
		}, startAt)

		s.NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, syncUntil))
		result, err := s.Charges.ListCharges(ctx, charges.ListChargesInput{
			Namespace:      s.Namespace,
			SubscriptionID: filter.NewULIDIn(subscriptionView.Subscription.ID),
			ChargeTypes:    []chargesmeta.ChargeType{chargesmeta.ChargeTypeUsageBased},
		})
		s.NoError(err)
		s.Require().Len(result.Items, 1)
		chargeUnion, err := result.Items[0].AsUsageBasedCharge()
		s.NoError(err)
		charge, err := chargeUnion.AsCreditsOnly()
		s.NoError(err)
		chargeID = charge.GetChargeID()
		overrideFields = charge.Intent.GetEffectiveIntent().IntentMutableFields.Clone()
		overrideFields.Name = "customer usage override"
		overrideFields.Price = *productcatalog.NewPriceFrom(productcatalog.UnitPrice{
			Amount: alpacadecimal.NewFromFloat(2),
		})

		_, err = s.Charges.SetCustomerChargeOverride(ctx, charges.SetCustomerChargeOverrideInput{
			Namespace:  s.Namespace,
			CustomerID: s.Customer.ID,
			ChargeID:   chargeID.ID,
			UsageBased: &overrideFields,
		})
		s.NoError(err)
	})

	s.Run("when cancellation sync changes the source period", func() {
		clock.SetTime(cancelAt)
		model, err := s.SubscriptionService.Cancel(ctx, subscriptionView.Subscription.NamespacedID, subscription.Timing{
			Enum: lo.ToPtr(subscription.TimingImmediate),
		})
		s.NoError(err)
		canceledView, err := s.SubscriptionService.GetView(ctx, model.NamespacedID)
		s.NoError(err)
		s.NoError(s.Service.SyncByID(ctx, canceledView.Subscription.NamespacedID, cancelAt))
	})

	s.Run("then the override remains effective over the changed base", func() {
		result, err := s.Charges.GetByID(ctx, charges.GetByIDInput{ChargeID: chargeID})
		s.NoError(err)
		chargeUnion, err := result.AsUsageBasedCharge()
		s.NoError(err)
		charge, err := chargeUnion.AsCreditsOnly()
		s.NoError(err)
		s.Equal(cancelAt, charge.Intent.GetBaseIntent().ServicePeriod.To)
		s.Equal(overrideFields, *charge.Intent.GetOverrideLayerMutableFields())
		s.Equal(overrideFields, charge.Intent.GetEffectiveIntent().IntentMutableFields)
	})

	s.Run("when clearing the override after reconciliation", func() {
		result, err := s.Charges.ClearCustomerChargeOverride(ctx, charges.ClearCustomerChargeOverrideInput{
			Namespace:  s.Namespace,
			CustomerID: s.Customer.ID,
			ChargeID:   chargeID.ID,
		})
		s.NoError(err)
		chargeUnion, err := result.AsUsageBasedCharge()
		s.NoError(err)
		charge, err := chargeUnion.AsCreditsOnly()
		s.NoError(err)
		s.Equal(usagebased.StatusActiveRealizationWaitingForCollection, charge.Status)
	})

	s.Run("then the latest reconciled base becomes effective", func() {
		result, err := s.Charges.GetByID(ctx, charges.GetByIDInput{ChargeID: chargeID})
		s.NoError(err)
		chargeUnion, err := result.AsUsageBasedCharge()
		s.NoError(err)
		charge, err := chargeUnion.AsCreditsOnly()
		s.NoError(err)
		s.Nil(charge.Intent.GetOverrideLayerMutableFields())
		s.Equal(cancelAt, charge.Intent.GetEffectiveServicePeriod().To)
		s.Equal(charge.Intent.GetBaseIntent().IntentMutableFields, charge.Intent.GetEffectiveIntent().IntentMutableFields)
	})
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) TestCreditsOnlyUsageBasedMidPeriodCancellation() {
	// Given:
	// - a subscription is created with credits_only settlement
	// - the subscription is single phase with a monthly usage based charge priced at $1 per usage
	// - the next two billing cycles are provisioned
	// - usage is recorded both before and after the mid-period cancellation timestamp
	//
	// When:
	// - the subscription is canceled mid-period
	// - the subscription is synchronized again
	//
	// Then:
	// - the current usage based charge is shrunk in place to the cancellation boundary
	// - synchronization advances the remaining charge through its final realization
	// - usage before the cancellation boundary is allocated and collection is scheduled
	// - the future usage based charge is deleted
	ctx := s.testContext()
	setupAt := s.mustParseTime("2024-01-01T00:00:00Z")
	startAt := s.mustParseTime("2024-02-01T00:00:00Z")
	initialSyncUntil := s.mustParseTime("2024-02-20T00:00:00Z")
	cancelAt := s.mustParseTime("2024-02-16T00:00:00Z")

	clock.SetTime(setupAt)
	defer clock.ResetTime()

	unitPrice := productcatalog.NewPriceFrom(productcatalog.UnitPrice{
		Amount: alpacadecimal.NewFromFloat(1),
	})

	subscriptionView := s.createSubscriptionFromPlanAt(plan.CreatePlanInput{
		NamespacedModel: models.NamespacedModel{
			Namespace: s.Namespace,
		},
		Plan: productcatalog.Plan{
			PlanMeta: productcatalog.PlanMeta{
				Name:           "Credits Only Usage Based Mid Period Cancellation",
				Key:            "credits-only-usage-based-mid-period-cancellation",
				Version:        1,
				Currency:       currencies.NewCurrencyReference(currencyx.Code(currency.USD)),
				SettlementMode: productcatalog.CreditOnlySettlementMode,
				BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
				ProRatingConfig: productcatalog.ProRatingConfig{
					Enabled: true,
					Mode:    productcatalog.ProRatingModeProratePrices,
				},
			},
			Phases: []productcatalog.Phase{
				{
					PhaseMeta: s.phaseMeta("first-phase", ""),
					RateCards: productcatalog.RateCards{
						&productcatalog.UsageBasedRateCard{
							RateCardMeta: productcatalog.RateCardMeta{
								Name:    s.APIRequestsTotalFeature.Key,
								Key:     s.APIRequestsTotalFeature.Key,
								Feature: productcatalog.NewFeatureReference(lo.ToPtr(s.APIRequestsTotalFeature.ID), lo.ToPtr(s.APIRequestsTotalFeature.Key)),
								Price:   unitPrice,
							},
							BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
						},
					},
				},
			},
		},
	}, startAt)

	timeline := timeutil.NewSimpleTimeline([]time.Time{
		s.mustParseTime("2024-02-01T00:00:00Z"),
		s.mustParseTime("2024-03-01T00:00:00Z"),
		s.mustParseTime("2024-04-01T00:00:00Z"),
	})
	periods := timeline.GetClosedPeriods()
	invoiceAt := timeline.GetTimes()[1:]

	expectedCharges := []expectedUsageBasedCharge{
		{
			ChildUniqueReferenceIDs: recurringLineMatcher{
				PhaseKey:  "first-phase",
				ItemKey:   s.APIRequestsTotalFeature.Key,
				Version:   0,
				PeriodMin: 0,
				PeriodMax: 1,
			}.ChildIDs(subscriptionView.Subscription.ID),
			ServicePeriods:     periods,
			FullServicePeriods: periods,
			BillingPeriods:     periods,
			InvoiceAt:          invoiceAt,
			FeatureKey:         s.APIRequestsTotalFeature.Key,
			Price:              *unitPrice,
		},
	}

	var originalSecondPeriodCharge usagebased.CreditsOnlyCharge
	var originalFirstPeriodCharge usagebased.CreditsOnlyCharge

	s.Run("provisions the current and next billing cycle", func() {
		s.NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, initialSyncUntil))

		provisionedCharges := s.expectCreditsOnlyUsageBasedCharges(ctx, subscriptionView.Subscription.ID, expectedCharges)
		s.Len(provisionedCharges, 2)
		originalFirstPeriodCharge = provisionedCharges[0]
		originalSecondPeriodCharge = provisionedCharges[1]
	})

	s.Run("canceling mid-period shrinks the current usage based charge and deletes the future one", func() {
		s.MockStreamingConnector.AddSimpleEvent(
			s.APIRequestsTotalFeature.Key,
			3,
			periods[0].From.Add(24*time.Hour),
		)
		s.MockStreamingConnector.AddSimpleEvent(
			s.APIRequestsTotalFeature.Key,
			5,
			cancelAt.Add(-24*time.Hour),
		)
		s.MockStreamingConnector.AddSimpleEvent(
			s.APIRequestsTotalFeature.Key,
			13,
			cancelAt.Add(24*time.Hour),
		)

		beforeShrinkChargeRes, err := s.Charges.GetByID(ctx, charges.GetByIDInput{
			ChargeID: chargesmeta.ChargeID{
				Namespace: s.Namespace,
				ID:        originalFirstPeriodCharge.ID,
			},
			Expands: chargesmeta.Expands{
				chargesmeta.ExpandRealizations,
			},
		})
		s.NoError(err)

		beforeShrinkChargeUnion, err := beforeShrinkChargeRes.AsUsageBasedCharge()
		s.NoError(err)
		beforeShrinkCharge, err := beforeShrinkChargeUnion.AsCreditsOnly()
		s.NoError(err)
		s.Empty(beforeShrinkCharge.Realizations)

		clock.FreezeTime(cancelAt)
		defer clock.UnFreeze()

		subscriptionModel, err := s.SubscriptionService.Cancel(ctx, subscriptionView.Subscription.NamespacedID, subscription.Timing{
			Enum: lo.ToPtr(subscription.TimingImmediate),
		})
		s.NoError(err)

		subscriptionView, err = s.SubscriptionService.GetView(ctx, subscriptionModel.NamespacedID)
		s.NoError(err)

		s.NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, initialSyncUntil))

		remainingCharges := s.expectCreditsOnlyUsageBasedCharges(ctx, subscriptionView.Subscription.ID, []expectedUsageBasedCharge{
			{
				ChildUniqueReferenceIDs: []string{expectedCharges[0].ChildUniqueReferenceIDs[0]},
				ServicePeriods: []timeutil.ClosedPeriod{
					{
						From: periods[0].From,
						To:   cancelAt,
					},
				},
				FullServicePeriods: []timeutil.ClosedPeriod{periods[0]},
				BillingPeriods: []timeutil.ClosedPeriod{
					{
						From: periods[0].From,
						To:   cancelAt,
					},
				},
				InvoiceAt:  []time.Time{cancelAt},
				FeatureKey: s.APIRequestsTotalFeature.Key,
				Price:      *unitPrice,
			},
		})
		s.Len(remainingCharges, 1)
		s.Equal(originalFirstPeriodCharge.ID, remainingCharges[0].ID)

		afterShrinkChargeRes, err := s.Charges.GetByID(ctx, charges.GetByIDInput{
			ChargeID: chargesmeta.ChargeID{
				Namespace: s.Namespace,
				ID:        remainingCharges[0].ID,
			},
			Expands: chargesmeta.Expands{
				chargesmeta.ExpandRealizations,
			},
		})
		s.NoError(err)

		afterShrinkChargeUnion, err := afterShrinkChargeRes.AsUsageBasedCharge()
		s.NoError(err)
		afterShrinkCharge, err := afterShrinkChargeUnion.AsCreditsOnly()
		s.NoError(err)
		s.Equal(usagebased.StatusActiveRealizationWaitingForCollection, afterShrinkCharge.Status)
		s.Require().NotNil(afterShrinkCharge.State.AdvanceAfter)
		s.True(afterShrinkCharge.State.AdvanceAfter.Equal(cancelAt.Add(usagebased.InternalCollectionPeriod)))
		s.Require().Len(afterShrinkCharge.Realizations, 1)
		finalRun := afterShrinkCharge.Realizations[0]
		s.Equal(usagebased.RealizationRunTypeFinalRealization, finalRun.Type)
		s.Equal(cancelAt, finalRun.StoredAtLT)
		s.Equal(cancelAt, finalRun.ServicePeriodTo)
		require.Equal(s.T(), float64(8), finalRun.MeteredQuantity.InexactFloat64())
		finalRevenue, err := afterShrinkCharge.GetRevenueRecognitionBases().GetByRealizationRun(finalRun)
		s.NoError(err)
		require.Equal(s.T(), float64(8), finalRevenue.CreditsAllocated.Sum().InexactFloat64())

		deletedChargeRes, err := s.Charges.GetByID(ctx, charges.GetByIDInput{
			ChargeID: chargesmeta.ChargeID{
				Namespace: s.Namespace,
				ID:        originalSecondPeriodCharge.ID,
			},
		})
		s.NoError(err)

		deletedChargeUnion, err := deletedChargeRes.AsUsageBasedCharge()
		s.NoError(err)
		deletedCharge, err := deletedChargeUnion.AsCreditsOnly()
		s.NoError(err)
		s.Equal(usagebased.StatusDeleted, deletedCharge.Status)
		s.NotNil(deletedCharge.DeletedAt)
		s.Equal(expectedCharges[0].ChildUniqueReferenceIDs[1], lo.FromPtr(deletedCharge.Intent.GetUniqueReferenceID()))
	})
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) TestCreditsOnlyUsageBasedChargeProvisionedAheadIsActivatedByAdvance() {
	ctx := s.testContext()
	startAt := s.mustParseTime("2024-02-01T00:00:00Z")
	march := s.mustParseTime("2024-03-01T00:00:00Z")
	april := s.mustParseTime("2024-04-01T00:00:00Z")

	clock.FreezeTime(s.mustParseTime("2024-01-01T00:00:00Z"))
	defer clock.UnFreeze()

	unitPrice := productcatalog.NewPriceFrom(productcatalog.UnitPrice{
		Amount: alpacadecimal.NewFromFloat(1),
	})

	subscriptionView := s.createSubscriptionFromPlanAt(plan.CreatePlanInput{
		NamespacedModel: models.NamespacedModel{
			Namespace: s.Namespace,
		},
		Plan: productcatalog.Plan{
			PlanMeta: productcatalog.PlanMeta{
				Name:           "Credits Only Usage Based",
				Key:            "credits-only-usage-based",
				Version:        1,
				Currency:       currencies.NewCurrencyReference(currencyx.Code(currency.USD)),
				SettlementMode: productcatalog.CreditOnlySettlementMode,
				BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
			},
			Phases: []productcatalog.Phase{
				{
					PhaseMeta: s.phaseMeta("first-phase", ""),
					RateCards: productcatalog.RateCards{
						&productcatalog.UsageBasedRateCard{
							RateCardMeta: productcatalog.RateCardMeta{
								Name:    s.APIRequestsTotalFeature.Key,
								Key:     s.APIRequestsTotalFeature.Key,
								Feature: productcatalog.NewFeatureReference(lo.ToPtr(s.APIRequestsTotalFeature.ID), lo.ToPtr(s.APIRequestsTotalFeature.Key)),
								Price:   unitPrice,
							},
							BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
						},
					},
				},
			},
		},
	}, startAt)

	// Given a sync in mid-February: February's charge is created inside its service
	// period, March's a month before its service period starts.
	clock.FreezeTime(s.mustParseTime("2024-02-15T00:00:00Z"))
	defer clock.UnFreeze()
	s.Require().NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, clock.Now()))

	periods := []timeutil.ClosedPeriod{{From: startAt, To: march}, {From: march, To: april}}
	provisionedCharges := s.expectCreditsOnlyUsageBasedCharges(ctx, subscriptionView.Subscription.ID, []expectedUsageBasedCharge{{
		ChildUniqueReferenceIDs: recurringLineMatcher{
			PhaseKey:  "first-phase",
			ItemKey:   s.APIRequestsTotalFeature.Key,
			PeriodMax: 1,
		}.ChildIDs(subscriptionView.Subscription.ID),
		ServicePeriods:     periods,
		FullServicePeriods: periods,
		BillingPeriods:     periods,
		InvoiceAt:          []time.Time{march, april},
		FeatureKey:         s.APIRequestsTotalFeature.Key,
		Price:              *unitPrice,
	}})
	s.Require().Len(provisionedCharges, 2)
	februaryCharge, marchCharge := provisionedCharges[0], provisionedCharges[1]
	s.Equal(usagebased.StatusActive, februaryCharge.Status)
	s.Equal(usagebased.StatusCreated, marchCharge.Status)
	// The advance worker finds customers through advance_after. March's charge has
	// none, so it relies on another charge of the customer coming due.
	s.Nil(marchCharge.State.AdvanceAfter)

	// February has usage, so its charge can be realized once the month is over.
	s.MockStreamingConnector.AddSimpleEvent(s.APIRequestsTotalFeature.Key, 3, startAt.Add(24*time.Hour))

	// When March starts and only the advance worker runs, with no further subscription sync.
	clock.FreezeTime(march.Add(time.Hour))
	defer clock.UnFreeze()
	customersToAdvance, err := s.Charges.ListCustomersToAdvance(ctx, charges.ListCustomersToAdvanceInput{
		Namespaces:      []string{s.Namespace},
		AdvanceAfterLTE: clock.Now(),
	})
	s.Require().NoError(err)
	s.Require().Contains(customersToAdvance.Items, s.Customer.GetID(), "February's charge is due, which gets the customer picked up")
	_, err = s.Charges.AdvanceCharges(ctx, charges.AdvanceChargesInput{Customer: s.Customer.GetID()})
	s.Require().NoError(err)

	// Then March's charge is active inside its own service period.
	activatedChargeRes, err := s.Charges.GetByID(ctx, charges.GetByIDInput{
		ChargeID: chargesmeta.ChargeID{Namespace: s.Namespace, ID: marchCharge.ID},
	})
	s.Require().NoError(err)
	activatedChargeUnion, err := activatedChargeRes.AsUsageBasedCharge()
	s.Require().NoError(err)
	activatedCharge, err := activatedChargeUnion.AsCreditsOnly()
	s.Require().NoError(err)
	s.Equal(usagebased.StatusActive, activatedCharge.Status)
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) TestCreditsOnlyUsageBasedChargeProvisionedBeforeStartIsActivatedByNextSync() {
	ctx := s.testContext()
	startAt := s.mustParseTime("2024-02-01T00:00:00Z")
	march := s.mustParseTime("2024-03-01T00:00:00Z")
	april := s.mustParseTime("2024-04-01T00:00:00Z")

	clock.FreezeTime(s.mustParseTime("2024-01-15T00:00:00Z"))
	defer clock.UnFreeze()

	unitPrice := productcatalog.NewPriceFrom(productcatalog.UnitPrice{
		Amount: alpacadecimal.NewFromFloat(1),
	})

	subscriptionView := s.createSubscriptionFromPlanAt(plan.CreatePlanInput{
		NamespacedModel: models.NamespacedModel{
			Namespace: s.Namespace,
		},
		Plan: productcatalog.Plan{
			PlanMeta: productcatalog.PlanMeta{
				Name:           "Credits Only Usage Based",
				Key:            "credits-only-usage-based",
				Version:        1,
				Currency:       currencies.NewCurrencyReference(currencyx.Code(currency.USD)),
				SettlementMode: productcatalog.CreditOnlySettlementMode,
				BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
			},
			Phases: []productcatalog.Phase{
				{
					PhaseMeta: s.phaseMeta("first-phase", ""),
					RateCards: productcatalog.RateCards{
						&productcatalog.UsageBasedRateCard{
							RateCardMeta: productcatalog.RateCardMeta{
								Name:    s.APIRequestsTotalFeature.Key,
								Key:     s.APIRequestsTotalFeature.Key,
								Feature: productcatalog.NewFeatureReference(lo.ToPtr(s.APIRequestsTotalFeature.ID), lo.ToPtr(s.APIRequestsTotalFeature.Key)),
								Price:   unitPrice,
							},
							BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
						},
					},
				},
			},
		},
	}, startAt)

	// Given a sync before the subscription starts: only February's charge exists,
	// and nothing is scheduled to advance it.
	s.Require().NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, clock.Now()))

	periods := []timeutil.ClosedPeriod{{From: startAt, To: march}, {From: march, To: april}}
	childIDs := recurringLineMatcher{
		PhaseKey:  "first-phase",
		ItemKey:   s.APIRequestsTotalFeature.Key,
		PeriodMax: 1,
	}.ChildIDs(subscriptionView.Subscription.ID)
	provisionedCharges := s.expectCreditsOnlyUsageBasedCharges(ctx, subscriptionView.Subscription.ID, []expectedUsageBasedCharge{{
		ChildUniqueReferenceIDs: childIDs[:1],
		ServicePeriods:          periods[:1],
		FullServicePeriods:      periods[:1],
		BillingPeriods:          periods[:1],
		InvoiceAt:               []time.Time{march},
		FeatureKey:              s.APIRequestsTotalFeature.Key,
		Price:                   *unitPrice,
	}})
	s.Require().Len(provisionedCharges, 1)
	s.Equal(usagebased.StatusCreated, provisionedCharges[0].Status)
	s.Nil(provisionedCharges[0].State.AdvanceAfter)

	// When February starts, the advance worker has no reason to visit the customer.
	clock.FreezeTime(startAt.Add(time.Hour))
	defer clock.UnFreeze()
	customersToAdvance, err := s.Charges.ListCustomersToAdvance(ctx, charges.ListCustomersToAdvanceInput{
		Namespaces:      []string{s.Namespace},
		AdvanceAfterLTE: clock.Now(),
	})
	s.Require().NoError(err)
	s.NotContains(customersToAdvance.Items, s.Customer.GetID())

	// Then the next subscription sync activates February's charge while provisioning March's.
	s.Require().NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, clock.Now()))
	provisionedCharges = s.expectCreditsOnlyUsageBasedCharges(ctx, subscriptionView.Subscription.ID, []expectedUsageBasedCharge{{
		ChildUniqueReferenceIDs: childIDs,
		ServicePeriods:          periods,
		FullServicePeriods:      periods,
		BillingPeriods:          periods,
		InvoiceAt:               []time.Time{march, april},
		FeatureKey:              s.APIRequestsTotalFeature.Key,
		Price:                   *unitPrice,
	}})
	s.Require().Len(provisionedCharges, 2)
	s.Equal(usagebased.StatusActive, provisionedCharges[0].Status)
	s.Equal(usagebased.StatusCreated, provisionedCharges[1].Status)
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) TestCreditsOnlyMixedProvisioning() {
	// Given:
	// - a subscription is created with credits_only settlement
	// - the subscription is single phase with a usage based charge priced at $1 per usage
	// - the subscription is single phase with a flat fee charge of $100
	//
	// When:
	// - the charge is provisioned for the next two billing cycles
	//
	// Then:
	// - four charges are created with matching properties and child unique reference IDs
	// - the flat fee produces two in-advance charges and the usage-based item two in-arrears
	//   charges: both items cover the current and the next billing cycle
	ctx := s.testContext()
	setupAt := s.mustParseTime("2024-01-01T00:00:00Z")
	startAt := s.mustParseTime("2024-02-01T00:00:00Z")
	syncUntil := s.mustParseTime("2024-02-15T00:00:00Z")

	clock.SetTime(setupAt)
	defer clock.ResetTime()

	unitPrice := productcatalog.NewPriceFrom(productcatalog.UnitPrice{
		Amount: alpacadecimal.NewFromFloat(1),
	})

	subscriptionView := s.createSubscriptionFromPlanAt(plan.CreatePlanInput{
		NamespacedModel: models.NamespacedModel{
			Namespace: s.Namespace,
		},
		Plan: productcatalog.Plan{
			PlanMeta: productcatalog.PlanMeta{
				Name:           "Credits Only Mixed",
				Key:            "credits-only-mixed",
				Version:        1,
				Currency:       currencies.NewCurrencyReference(currencyx.Code(currency.USD)),
				SettlementMode: productcatalog.CreditOnlySettlementMode,
				BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
				ProRatingConfig: productcatalog.ProRatingConfig{
					Enabled: true,
					Mode:    productcatalog.ProRatingModeProratePrices,
				},
			},
			Phases: []productcatalog.Phase{
				{
					PhaseMeta: s.phaseMeta("first-phase", ""),
					RateCards: productcatalog.RateCards{
						&productcatalog.FlatFeeRateCard{
							RateCardMeta: productcatalog.RateCardMeta{
								Name: "flat-fee",
								Key:  "flat-fee",
								Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
									Amount:      alpacadecimal.NewFromFloat(100),
									PaymentTerm: productcatalog.InAdvancePaymentTerm,
								}),
							},
							BillingCadence: lo.ToPtr(datetime.MustParseDuration(s.T(), "P1M")),
						},
						&productcatalog.UsageBasedRateCard{
							RateCardMeta: productcatalog.RateCardMeta{
								Name:    s.APIRequestsTotalFeature.Key,
								Key:     s.APIRequestsTotalFeature.Key,
								Feature: productcatalog.NewFeatureReference(lo.ToPtr(s.APIRequestsTotalFeature.ID), lo.ToPtr(s.APIRequestsTotalFeature.Key)),
								Price:   unitPrice,
							},
							BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
						},
					},
				},
			},
		},
	}, startAt)
	timeline := timeutil.NewSimpleTimeline([]time.Time{
		s.mustParseTime("2024-02-01T00:00:00Z"),
		s.mustParseTime("2024-03-01T00:00:00Z"),
		s.mustParseTime("2024-04-01T00:00:00Z"),
	})
	periods := timeline.GetClosedPeriods()
	flatFeeInvoiceAt := timeline.GetTimes()[:len(timeline.GetTimes())-1]
	usageBasedInvoiceAt := timeline.GetTimes()[1:]

	expectedFlatFeeCharges := []expectedFlatFeeCharge{
		{
			ChildUniqueReferenceIDs: recurringLineMatcher{
				PhaseKey:  "first-phase",
				ItemKey:   "flat-fee",
				Version:   0,
				PeriodMin: 0,
				PeriodMax: 1,
			}.ChildIDs(subscriptionView.Subscription.ID),
			ServicePeriods:     periods,
			FullServicePeriods: periods,
			BillingPeriods:     periods,
			InvoiceAt:          flatFeeInvoiceAt,
		},
	}

	expectedUsageBasedCharges := []expectedUsageBasedCharge{
		{
			ChildUniqueReferenceIDs: recurringLineMatcher{
				PhaseKey:  "first-phase",
				ItemKey:   s.APIRequestsTotalFeature.Key,
				Version:   0,
				PeriodMin: 0,
				PeriodMax: 1,
			}.ChildIDs(subscriptionView.Subscription.ID),
			ServicePeriods:     periods,
			FullServicePeriods: periods,
			BillingPeriods:     periods,
			InvoiceAt:          usageBasedInvoiceAt,
			FeatureKey:         s.APIRequestsTotalFeature.Key,
			Price:              *unitPrice,
		},
	}

	s.NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, syncUntil))
	s.expectCreditsOnlyMixedCharges(ctx, subscriptionView.Subscription.ID, expectedFlatFeeCharges, expectedUsageBasedCharges)
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) expectCreditsOnlyMixedCharges(ctx context.Context, subscriptionID string, expectedFlatFee []expectedFlatFeeCharge, expectedUsageBased []expectedUsageBasedCharge) {
	s.T().Helper()

	flatFeeResult, err := s.Charges.ListCharges(ctx, charges.ListChargesInput{
		Namespace:      s.Namespace,
		SubscriptionID: filter.NewULIDIn(subscriptionID),
		ChargeTypes:    []chargesmeta.ChargeType{chargesmeta.ChargeTypeFlatFee},
	})
	s.NoError(err)

	usageBasedResult, err := s.Charges.ListCharges(ctx, charges.ListChargesInput{
		Namespace:      s.Namespace,
		SubscriptionID: filter.NewULIDIn(subscriptionID),
		ChargeTypes:    []chargesmeta.ChargeType{chargesmeta.ChargeTypeUsageBased},
	})
	s.NoError(err)

	flatFeeCharges := make([]flatfee.Charge, 0, len(flatFeeResult.Items))
	for _, charge := range flatFeeResult.Items {
		flatFeeCharge, err := charge.AsFlatFeeCharge()
		s.NoError(err)
		flatFeeCharges = append(flatFeeCharges, flatFeeCharge)
	}

	usageBasedCharges := make([]usagebased.CreditsOnlyCharge, 0, len(usageBasedResult.Items))
	for _, charge := range usageBasedResult.Items {
		usageBasedChargeUnion, err := charge.AsUsageBasedCharge()
		s.NoError(err)
		usageBasedCharge, err := usageBasedChargeUnion.AsCreditsOnly()
		s.NoError(err)
		usageBasedCharges = append(usageBasedCharges, usageBasedCharge)
	}

	expectedChargeCount := lo.SumBy(expectedFlatFee, func(charge expectedFlatFeeCharge) int {
		return len(charge.ChildUniqueReferenceIDs)
	}) + lo.SumBy(expectedUsageBased, func(charge expectedUsageBasedCharge) int {
		return len(charge.ChildUniqueReferenceIDs)
	})

	slices.SortFunc(flatFeeCharges, func(left, right flatfee.Charge) int {
		return left.Intent.GetBaseIntent().ServicePeriod.From.Compare(right.Intent.GetBaseIntent().ServicePeriod.From)
	})
	slices.SortFunc(usageBasedCharges, func(left, right usagebased.CreditsOnlyCharge) int {
		return left.Intent.GetBaseIntent().ServicePeriod.From.Compare(right.Intent.GetBaseIntent().ServicePeriod.From)
	})

	s.Equal(expectedChargeCount, len(flatFeeCharges)+len(usageBasedCharges))

	s.assertExpectedFlatFeeCharges(ctx, subscriptionID, flatFeeCharges, expectedFlatFee)
	s.assertExpectedUsageBasedCharges(ctx, subscriptionID, usageBasedCharges, expectedUsageBased)
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) expectCreditsOnlyFlatFeeCharges(ctx context.Context, subscriptionID string, expected []expectedFlatFeeCharge) []flatfee.Charge {
	s.T().Helper()

	res, err := s.Charges.ListCharges(ctx, charges.ListChargesInput{
		Namespace:      s.Namespace,
		SubscriptionID: filter.NewULIDIn(subscriptionID),
		ChargeTypes:    []chargesmeta.ChargeType{chargesmeta.ChargeTypeFlatFee},
	})
	s.NoError(err)

	out := make([]flatfee.Charge, 0, len(res.Items))
	for _, charge := range res.Items {
		flatFeeCharge, err := charge.AsFlatFeeCharge()
		s.NoError(err)
		out = append(out, flatFeeCharge)
	}

	slices.SortFunc(out, func(left, right flatfee.Charge) int {
		return left.Intent.GetBaseIntent().ServicePeriod.From.Compare(right.Intent.GetBaseIntent().ServicePeriod.From)
	})

	s.assertExpectedFlatFeeCharges(ctx, subscriptionID, out, expected)

	return out
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) assertExpectedFlatFeeCharges(ctx context.Context, subscriptionID string, out []flatfee.Charge, expected []expectedFlatFeeCharge) {
	s.T().Helper()

	expectedChargeCount := lo.SumBy(expected, func(charge expectedFlatFeeCharge) int {
		return len(charge.ChildUniqueReferenceIDs)
	})
	s.Len(out, expectedChargeCount)

	for expectedIdx, expectedCharge := range expected {
		for periodIdx, childID := range expectedCharge.ChildUniqueReferenceIDs {
			charge, found := lo.Find(out, func(charge flatfee.Charge) bool {
				return charge.Intent.GetUniqueReferenceID() != nil && *charge.Intent.GetUniqueReferenceID() == childID
			})
			if !found {
				s.T().Fatalf("expected[%d] charge[%d] not found with child unique reference id %s", expectedIdx, periodIdx, childID)
			}

			expectedPhaseID := s.getExpectedPhaseIDForChildReference(ctx, subscriptionID, childID)

			s.NotNilf(charge.Intent.GetUniqueReferenceID(), "expected[%d] charge[%d] should have child unique reference id", expectedIdx, periodIdx)
			s.Equalf(childID, lo.FromPtr(charge.Intent.GetUniqueReferenceID()), "expected[%d] charge[%d] child unique reference id", expectedIdx, periodIdx)
			s.Equalf(expectedCharge.ServicePeriods[periodIdx], charge.Intent.GetBaseIntent().ServicePeriod, "expected[%d] charge[%d] service period", expectedIdx, periodIdx)
			s.Equalf(expectedCharge.FullServicePeriods[periodIdx], charge.Intent.GetBaseIntent().FullServicePeriod, "expected[%d] charge[%d] full service period", expectedIdx, periodIdx)
			s.Equalf(expectedCharge.BillingPeriods[periodIdx], charge.Intent.GetBaseIntent().BillingPeriod, "expected[%d] charge[%d] billing period", expectedIdx, periodIdx)
			s.Equalf(expectedCharge.InvoiceAt[periodIdx], charge.Intent.GetBaseIntent().InvoiceAt, "expected[%d] charge[%d] invoice at", expectedIdx, periodIdx)
			s.Equalf(productcatalog.CreditOnlySettlementMode, charge.Intent.GetSettlementMode(), "expected[%d] charge[%d] settlement mode", expectedIdx, periodIdx)
			s.Equalf(productcatalog.InAdvancePaymentTerm, charge.Intent.GetBaseIntent().PaymentTerm, "expected[%d] charge[%d] payment term", expectedIdx, periodIdx)
			s.Equalf(string(currency.USD), charge.Intent.GetCurrency().GetCode().String(), "expected[%d] charge[%d] currency", expectedIdx, periodIdx)
			s.Equalf(expectedCharge.amountBeforeProration(periodIdx), charge.Intent.GetBaseIntent().AmountBeforeProration, "expected[%d] charge[%d] amount before proration", expectedIdx, periodIdx)
			s.Equalf(expectedCharge.amountAfterProration(periodIdx), charge.State.AmountAfterProration, "expected[%d] charge[%d] amount after proration", expectedIdx, periodIdx)
			s.Equalf(subscriptionID, charge.Intent.GetSubscription().SubscriptionID, "expected[%d] charge[%d] subscription id", expectedIdx, periodIdx)
			s.Equalf(expectedPhaseID, charge.Intent.GetSubscription().PhaseID, "expected[%d] charge[%d] subscription phase id", expectedIdx, periodIdx)
			s.Equalf("flat-fee", charge.Intent.GetBaseIntent().Name, "expected[%d] charge[%d] charge name", expectedIdx, periodIdx)
		}
	}
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) expectCreditsOnlyUsageBasedCharges(ctx context.Context, subscriptionID string, expected []expectedUsageBasedCharge) []usagebased.CreditsOnlyCharge {
	s.T().Helper()

	res, err := s.Charges.ListCharges(ctx, charges.ListChargesInput{
		Namespace:      s.Namespace,
		SubscriptionID: filter.NewULIDIn(subscriptionID),
		ChargeTypes:    []chargesmeta.ChargeType{chargesmeta.ChargeTypeUsageBased},
	})
	s.NoError(err)

	out := make([]usagebased.CreditsOnlyCharge, 0, len(res.Items))
	for _, charge := range res.Items {
		usageBasedChargeUnion, err := charge.AsUsageBasedCharge()
		s.NoError(err)
		usageBasedCharge, err := usageBasedChargeUnion.AsCreditsOnly()
		s.NoError(err)
		out = append(out, usageBasedCharge)
	}

	slices.SortFunc(out, func(left, right usagebased.CreditsOnlyCharge) int {
		return left.Intent.GetBaseIntent().ServicePeriod.From.Compare(right.Intent.GetBaseIntent().ServicePeriod.From)
	})

	s.assertExpectedUsageBasedCharges(ctx, subscriptionID, out, expected)

	return out
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) assertExpectedUsageBasedCharges(ctx context.Context, subscriptionID string, out []usagebased.CreditsOnlyCharge, expected []expectedUsageBasedCharge) {
	s.T().Helper()

	expectedChargeCount := lo.SumBy(expected, func(charge expectedUsageBasedCharge) int {
		return len(charge.ChildUniqueReferenceIDs)
	})
	s.Len(out, expectedChargeCount)

	for expectedIdx, expectedCharge := range expected {
		for periodIdx, childID := range expectedCharge.ChildUniqueReferenceIDs {
			charge, found := lo.Find(out, func(charge usagebased.CreditsOnlyCharge) bool {
				return charge.Intent.GetUniqueReferenceID() != nil && *charge.Intent.GetUniqueReferenceID() == childID
			})
			if !found {
				s.T().Fatalf("expected[%d] charge[%d] not found with child unique reference id %s", expectedIdx, periodIdx, childID)
			}

			expectedPhaseID := s.getExpectedPhaseIDForChildReference(ctx, subscriptionID, childID)

			s.NotNilf(charge.Intent.GetUniqueReferenceID(), "expected[%d] charge[%d] should have child unique reference id", expectedIdx, periodIdx)
			s.Equalf(childID, lo.FromPtr(charge.Intent.GetUniqueReferenceID()), "expected[%d] charge[%d] child unique reference id", expectedIdx, periodIdx)
			s.Equalf(expectedCharge.ServicePeriods[periodIdx], charge.Intent.GetBaseIntent().ServicePeriod, "expected[%d] charge[%d] service period", expectedIdx, periodIdx)
			s.Equalf(expectedCharge.FullServicePeriods[periodIdx], charge.Intent.GetBaseIntent().FullServicePeriod, "expected[%d] charge[%d] full service period", expectedIdx, periodIdx)
			s.Equalf(expectedCharge.BillingPeriods[periodIdx], charge.Intent.GetBaseIntent().BillingPeriod, "expected[%d] charge[%d] billing period", expectedIdx, periodIdx)
			s.Equalf(expectedCharge.InvoiceAt[periodIdx], charge.Intent.GetBaseIntent().InvoiceAt, "expected[%d] charge[%d] invoice at", expectedIdx, periodIdx)
			s.Equalf(productcatalog.CreditOnlySettlementMode, charge.Intent.GetSettlementMode(), "expected[%d] charge[%d] settlement mode", expectedIdx, periodIdx)
			s.Equalf(string(currency.USD), charge.Intent.GetCurrency().GetCode().String(), "expected[%d] charge[%d] currency", expectedIdx, periodIdx)
			s.Equalf(expectedCharge.FeatureKey, charge.Intent.GetBaseIntent().FeatureKey, "expected[%d] charge[%d] feature key", expectedIdx, periodIdx)
			s.Equalf(expectedCharge.Price, charge.Intent.GetBaseIntent().Price, "expected[%d] charge[%d] price", expectedIdx, periodIdx)
			s.Equalf(subscriptionID, charge.Intent.GetSubscription().SubscriptionID, "expected[%d] charge[%d] subscription id", expectedIdx, periodIdx)
			s.Equalf(expectedPhaseID, charge.Intent.GetSubscription().PhaseID, "expected[%d] charge[%d] subscription phase id", expectedIdx, periodIdx)
			s.Equalf(s.APIRequestsTotalFeature.Key, charge.Intent.GetBaseIntent().Name, "expected[%d] charge[%d] charge name", expectedIdx, periodIdx)
		}
	}
}

func (s *CreditsOnlySubscriptionHandlerTestSuite) getExpectedPhaseIDForChildReference(ctx context.Context, subscriptionID string, childID string) string {
	s.T().Helper()

	parts := strings.Split(childID, "/")
	s.Len(parts, 5, "invalid child unique reference id format")
	s.Equal(subscriptionID, parts[0], "child unique reference id subscription id")

	subscriptionView, err := s.SubscriptionService.GetView(ctx, models.NamespacedID{
		Namespace: s.Namespace,
		ID:        subscriptionID,
	})
	s.NoError(err)

	return s.getPhaseByKey(s.T(), subscriptionView, parts[1]).SubscriptionPhase.ID
}

// TestCreditsOnlyFlatFeeTaxCodePropagation verifies that a flat-fee rate card with a TaxConfig set
// in the subscription plan propagates TaxCodeID and TaxBehavior to the resulting charge intent
// after the sync. Guards the patchcharge.go → meta.Intent.GetTaxConfig() path.
func (s *CreditsOnlySubscriptionHandlerTestSuite) TestCreditsOnlyFlatFeeTaxCodePropagation() {
	ctx := s.testContext()
	setupAt := s.mustParseTime("2024-01-01T00:00:00Z")
	startAt := s.mustParseTime("2024-02-01T00:00:00Z")
	syncUntil := s.mustParseTime("2024-02-15T00:00:00Z")

	clock.SetTime(setupAt)
	defer clock.ResetTime()

	tc := s.TaxCodeEnv.CreateTaxCode(s.T(), s.Namespace, taxcode.CreateTaxCodeInput{
		Key:  "txcd-sync-flatfee-01",
		Name: "Sync Flat Fee Tax Code",
	})

	subscriptionView := s.createSubscriptionFromPlanAt(plan.CreatePlanInput{
		NamespacedModel: models.NamespacedModel{
			Namespace: s.Namespace,
		},
		Plan: productcatalog.Plan{
			PlanMeta: productcatalog.PlanMeta{
				Name:           "Credits Only Flat Fee Tax Code",
				Key:            "credits-only-flat-fee-tax-code",
				Version:        1,
				Currency:       currencies.NewCurrencyReference(currencyx.Code(currency.USD)),
				SettlementMode: productcatalog.CreditOnlySettlementMode,
				BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
				ProRatingConfig: productcatalog.ProRatingConfig{
					Enabled: true,
					Mode:    productcatalog.ProRatingModeProratePrices,
				},
			},
			Phases: []productcatalog.Phase{
				{
					PhaseMeta: s.phaseMeta("first-phase", ""),
					RateCards: productcatalog.RateCards{
						&productcatalog.FlatFeeRateCard{
							RateCardMeta: productcatalog.RateCardMeta{
								Name: "flat-fee",
								Key:  "flat-fee",
								Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
									Amount:      alpacadecimal.NewFromFloat(100),
									PaymentTerm: productcatalog.InAdvancePaymentTerm,
								}),
								TaxConfig: &productcatalog.TaxCodeConfig{
									Behavior:  lo.ToPtr(productcatalog.InclusiveTaxBehavior),
									TaxCodeID: tc.ID,
								},
							},
							BillingCadence: lo.ToPtr(datetime.MustParseDuration(s.T(), "P1M")),
						},
					},
				},
			},
		},
	}, startAt)

	s.NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, syncUntil))

	res, err := s.Charges.ListCharges(ctx, charges.ListChargesInput{
		Namespace:      s.Namespace,
		SubscriptionID: filter.NewULIDIn(subscriptionView.Subscription.ID),
		ChargeTypes:    []chargesmeta.ChargeType{chargesmeta.ChargeTypeFlatFee},
	})
	s.NoError(err)
	s.Require().NotEmpty(res.Items)

	ffCharge, err := res.Items[0].AsFlatFeeCharge()
	s.NoError(err)

	s.Require().NotNil(ffCharge.Intent.GetTaxConfig().Behavior)
	s.Equal(productcatalog.InclusiveTaxBehavior, *ffCharge.Intent.GetTaxConfig().Behavior)
	s.Require().NotEmpty(ffCharge.Intent.GetTaxConfig().TaxCodeID)
	s.Equal(tc.ID, ffCharge.Intent.GetTaxConfig().TaxCodeID)
}

// TestCreditsOnlyUsageBasedTaxCodePropagation verifies that a usage-based rate card with a TaxConfig
// set in the subscription plan propagates TaxCodeID and TaxBehavior to the resulting charge intent
// after the sync. Guards the patchcharge.go → meta.Intent.GetTaxConfig() path.
func (s *CreditsOnlySubscriptionHandlerTestSuite) TestCreditsOnlyUsageBasedTaxCodePropagation() {
	ctx := s.testContext()
	setupAt := s.mustParseTime("2024-01-01T00:00:00Z")
	startAt := s.mustParseTime("2024-02-01T00:00:00Z")
	syncUntil := s.mustParseTime("2024-04-01T00:00:00Z")

	clock.SetTime(setupAt)
	defer clock.ResetTime()

	tc := s.TaxCodeEnv.CreateTaxCode(s.T(), s.Namespace, taxcode.CreateTaxCodeInput{
		Key:  "txcd-sync-usagebased-01",
		Name: "Sync Usage Based Tax Code",
	})

	unitPrice := productcatalog.NewPriceFrom(productcatalog.UnitPrice{
		Amount: alpacadecimal.NewFromFloat(1),
	})

	subscriptionView := s.createSubscriptionFromPlanAt(plan.CreatePlanInput{
		NamespacedModel: models.NamespacedModel{
			Namespace: s.Namespace,
		},
		Plan: productcatalog.Plan{
			PlanMeta: productcatalog.PlanMeta{
				Name:           "Credits Only Usage Based Tax Code",
				Key:            "credits-only-usage-based-tax-code",
				Version:        1,
				Currency:       currencies.NewCurrencyReference(currencyx.Code(currency.USD)),
				SettlementMode: productcatalog.CreditOnlySettlementMode,
				BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
				ProRatingConfig: productcatalog.ProRatingConfig{
					Enabled: true,
					Mode:    productcatalog.ProRatingModeProratePrices,
				},
			},
			Phases: []productcatalog.Phase{
				{
					PhaseMeta: s.phaseMeta("first-phase", ""),
					RateCards: productcatalog.RateCards{
						&productcatalog.UsageBasedRateCard{
							RateCardMeta: productcatalog.RateCardMeta{
								Name:    s.APIRequestsTotalFeature.Key,
								Key:     s.APIRequestsTotalFeature.Key,
								Feature: productcatalog.NewFeatureReference(lo.ToPtr(s.APIRequestsTotalFeature.ID), lo.ToPtr(s.APIRequestsTotalFeature.Key)),
								Price:   unitPrice,
								TaxConfig: &productcatalog.TaxCodeConfig{
									Behavior:  lo.ToPtr(productcatalog.ExclusiveTaxBehavior),
									TaxCodeID: tc.ID,
								},
							},
							BillingCadence: datetime.MustParseDuration(s.T(), "P1M"),
						},
					},
				},
			},
		},
	}, startAt)

	s.NoError(s.Service.SyncByID(ctx, subscriptionView.Subscription.NamespacedID, syncUntil))

	res, err := s.Charges.ListCharges(ctx, charges.ListChargesInput{
		Namespace:      s.Namespace,
		SubscriptionID: filter.NewULIDIn(subscriptionView.Subscription.ID),
		ChargeTypes:    []chargesmeta.ChargeType{chargesmeta.ChargeTypeUsageBased},
	})
	s.NoError(err)
	s.Require().NotEmpty(res.Items)

	ubChargeUnion, err := res.Items[0].AsUsageBasedCharge()
	s.NoError(err)
	ubCharge, err := ubChargeUnion.AsCreditsOnly()
	s.NoError(err)

	s.Require().NotNil(ubCharge.Intent.GetTaxConfig().Behavior)
	s.Equal(productcatalog.ExclusiveTaxBehavior, *ubCharge.Intent.GetTaxConfig().Behavior)
	s.Require().NotEmpty(ubCharge.Intent.GetTaxConfig().TaxCodeID)
	s.Equal(tc.ID, ubCharge.Intent.GetTaxConfig().TaxCodeID)
}
