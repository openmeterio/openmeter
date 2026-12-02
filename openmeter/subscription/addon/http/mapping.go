package httpdriver

import (
	"errors"
	"fmt"

	"github.com/samber/lo"

	apiv1models "github.com/openmeterio/openmeter/api/models"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	productcataloghttp "github.com/openmeterio/openmeter/openmeter/productcatalog/http"
	subscriptionhttp "github.com/openmeterio/openmeter/openmeter/productcatalog/subscription/http"
	"github.com/openmeterio/openmeter/openmeter/subscription"
	subscriptionaddon "github.com/openmeterio/openmeter/openmeter/subscription/addon"
	addondiff "github.com/openmeterio/openmeter/openmeter/subscription/addon/diff"
	subscriptionworkflow "github.com/openmeterio/openmeter/openmeter/subscription/workflow"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/slicesx"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

func MapCreateSubscriptionAddonRequestToInput(req apiv1models.SubscriptionAddonCreate) (subscriptionworkflow.AddAddonWorkflowInput, error) {
	timing, err := subscriptionhttp.MapAPITimingToTiming(req.Timing)
	if err != nil {
		return subscriptionworkflow.AddAddonWorkflowInput{}, fmt.Errorf("failed to cast Timing: %w", err)
	}

	r := subscriptionworkflow.AddAddonWorkflowInput{
		AddonID:         req.Addon.Id,
		InitialQuantity: req.Quantity,
		Timing:          timing,
	}

	if req.Metadata != nil {
		r.MetadataModel.Metadata = lo.FromPtr(req.Metadata)
	}

	return r, nil
}

// MapSubscriptionAddonToResponse maps a subscription add-on to its v1 shape. taxCodes must hold
// every Tax Code the add-on's rate cards reference: a missing entry is an error.
func MapSubscriptionAddonToResponse(view subscription.SubscriptionView, addon subscriptionaddon.SubscriptionAddon, taxCodes productcatalog.TaxCodesByID) (apiv1models.SubscriptionAddon, error) {
	now := clock.Now()

	// If instance is not found, quantity will be 0
	inst, _ := addon.GetInstanceAt(now)

	pers := lo.Map(addon.GetInstances(), func(i subscriptionaddon.SubscriptionAddonInstance, _ int) timeutil.OpenPeriod {
		return i.AsPeriod()
	})

	if len(pers) == 0 {
		return apiv1models.SubscriptionAddon{}, errors.New("no instances found")
	}

	union := lo.Reduce(pers, func(agg timeutil.OpenPeriod, item timeutil.OpenPeriod, _ int) timeutil.OpenPeriod {
		return agg.Union(item)
	}, pers[0])

	affectedMap := addondiff.GetAffectedItemIDs(view, addon)

	rateCards, err := slicesx.MapWithErr(addon.RateCards, func(r subscriptionaddon.SubscriptionAddonRateCard) (apiv1models.SubscriptionAddonRateCard, error) {
		rc, err := productcataloghttp.FromRateCard(r.AddonRateCard.RateCard, taxCodes)
		if err != nil {
			return apiv1models.SubscriptionAddonRateCard{}, fmt.Errorf("failed to cast RateCard: %w", err)
		}

		ids := affectedMap[r.AddonRateCard.RateCard.Key()]

		return apiv1models.SubscriptionAddonRateCard{
			RateCard:                    rc,
			AffectedSubscriptionItemIds: ids,
		}, nil
	})
	if err != nil {
		return apiv1models.SubscriptionAddon{}, fmt.Errorf("failed to cast RateCards: %w", err)
	}

	return apiv1models.SubscriptionAddon{
		Id:             addon.ID,
		CreatedAt:      addon.CreatedAt,
		UpdatedAt:      addon.UpdatedAt,
		DeletedAt:      addon.DeletedAt,
		Metadata:       lo.EmptyableToPtr(apiv1models.Metadata(addon.Metadata)),
		Description:    addon.Description,
		Name:           addon.Name,
		SubscriptionId: addon.SubscriptionID,
		Addon: struct {
			Id           string                        "json:\"id\""
			InstanceType apiv1models.AddonInstanceType "json:\"instanceType\""
			Key          string                        "json:\"key\""
			Version      int                           "json:\"version\""
		}{
			Id:           addon.Addon.ID,
			InstanceType: apiv1models.AddonInstanceType(addon.Addon.InstanceType),
			Key:          addon.Addon.Key,
			Version:      addon.Addon.Version,
		},
		ActiveFrom: *union.From,
		ActiveTo:   union.To,
		Quantity:   inst.Quantity,
		QuantityAt: now,
		Timeline: lo.Map(addon.GetInstances(), func(i subscriptionaddon.SubscriptionAddonInstance, _ int) apiv1models.SubscriptionAddonTimelineSegment {
			return apiv1models.SubscriptionAddonTimelineSegment{
				Quantity:   i.Quantity,
				ActiveFrom: i.CadencedModel.ActiveFrom,
				ActiveTo:   i.CadencedModel.ActiveTo,
			}
		}),
		RateCards: rateCards,
	}, nil
}
