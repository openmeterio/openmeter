package consumer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/samber/lo"
	"github.com/zeebo/xxh3"

	apiv1models "github.com/openmeterio/openmeter/api/models"
	customerconvert "github.com/openmeterio/openmeter/openmeter/customer/apiconvert"
	"github.com/openmeterio/openmeter/openmeter/entitlement"
	entitlementconvert "github.com/openmeterio/openmeter/openmeter/entitlement/apiconvert"
	"github.com/openmeterio/openmeter/openmeter/entitlement/snapshot"
	"github.com/openmeterio/openmeter/openmeter/notification"
	featureconvert "github.com/openmeterio/openmeter/openmeter/productcatalog/feature/apiconvert"
	subjectconvert "github.com/openmeterio/openmeter/openmeter/subject/apiconvert"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination"
)

func (b *EntitlementSnapshotHandler) isEntitlementResetEvent(event snapshot.SnapshotEvent) bool {
	// If this is not a valid threshold event, it cannot be a reset event
	if !b.isBalanceThresholdEvent(event) {
		return false
	}

	return event.Operation == snapshot.ValueOperationReset
}

func (b *EntitlementSnapshotHandler) handleAsEntitlementResetEvent(ctx context.Context, event snapshot.SnapshotEvent) error {
	affectedRulesPaged, err := b.Notification.ListRules(ctx, notification.ListRulesInput{
		Namespace: event.Namespace.ID,
		Type:      &filter.FilterString{Eq: lo.ToPtr(string(notification.EventTypeEntitlementReset))},
		Disabled:  &filter.FilterBoolean{Eq: lo.ToPtr(false)},
	})
	if err != nil {
		return fmt.Errorf("failed to list notification rules: %w", err)
	}

	affectedRules := lo.Filter(affectedRulesPaged.Items, func(rule notification.Rule, _ int) bool {
		if len(rule.Config.EntitlementReset.Features) == 0 {
			return true
		}

		return slices.Contains(rule.Config.EntitlementReset.Features, event.Entitlement.FeatureID) ||
			slices.Contains(rule.Config.EntitlementReset.Features, event.Entitlement.FeatureKey)
	})

	var errs []error

	for _, rule := range affectedRules {
		if err = b.handleResetRule(ctx, event, rule); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func (b *EntitlementSnapshotHandler) handleResetRule(ctx context.Context, event snapshot.SnapshotEvent, rule notification.Rule) error {
	dedupeHash := newEntitlementResetDedupeHash(event, rule.ID)

	// Redelivered snapshots must not create a second Event, so look for the one this rule
	// already created for this entitlement and usage period.
	lastEvents, err := b.Notification.ListEvents(ctx, notification.ListEventsInput{
		Page: pagination.Page{
			PageSize:   1,
			PageNumber: 1,
		},
		Namespaces:          []string{event.Namespace.ID},
		Type:                &filter.FilterString{Eq: lo.ToPtr(string(notification.EventTypeEntitlementReset))},
		RuleID:              &filter.FilterULID{FilterString: filter.FilterString{Eq: lo.ToPtr(rule.ID)}},
		DeduplicationHashes: []string{dedupeHash},
	})
	if err != nil {
		return fmt.Errorf("failed to list events [dedupe.hash=%s]: %w", dedupeHash, err)
	}

	if len(lastEvents.Items) > 0 {
		return nil
	}

	return b.createResetEvent(ctx, createEntitlementResetEventInput{
		Snapshot:   event,
		RuleID:     rule.ID,
		DedupeHash: dedupeHash,
	})
}

type createEntitlementResetEventInput struct {
	Snapshot   snapshot.SnapshotEvent
	RuleID     string
	DedupeHash string
}

func (b *EntitlementSnapshotHandler) createResetEvent(ctx context.Context, in createEntitlementResetEventInput) error {
	entitlementAPIEntity, err := entitlementconvert.ToAPIEntitlementMetered(&entitlement.EntitlementWithCustomer{Entitlement: in.Snapshot.Entitlement, Customer: in.Snapshot.Customer})
	if err != nil {
		return fmt.Errorf("failed to map entitlement value to API: %w", err)
	}

	annotations := models.Annotations{
		notification.AnnotationEventSubjectKey: in.Snapshot.Subject.Key,
		notification.AnnotationEventCustomerID: in.Snapshot.Customer.ID,
		notification.AnnotationEventFeatureKey: in.Snapshot.Feature.Key,
		// The key is shared with balance threshold Events because ListEvents only filters
		// deduplication hashes on it. The ereset_ prefix keeps the hashes apart.
		notification.AnnotationBalanceEventDedupeHash: in.DedupeHash,
	}

	if in.Snapshot.Subject.Id != "" {
		annotations[notification.AnnotationEventSubjectID] = in.Snapshot.Subject.Id
	}

	if in.Snapshot.Customer.Key != nil {
		annotations[notification.AnnotationEventCustomerKey] = *in.Snapshot.Customer.Key
	}

	if in.Snapshot.Feature.ID != "" {
		annotations[notification.AnnotationEventFeatureID] = in.Snapshot.Feature.ID
	}

	featureResp, err := featureconvert.ToAPIFeature(in.Snapshot.Feature)
	if err != nil {
		return fmt.Errorf("failed to map feature to API: %w", err)
	}

	resetPayload := notification.EntitlementResetPayload{
		Entitlement: *entitlementAPIEntity,
		Feature:     featureResp,
		Subject:     subjectconvert.ToAPISubject(in.Snapshot.Subject),
		Value:       apiv1models.EntitlementValue(*in.Snapshot.Value),
	}

	// TODO(OM-1508): As we're reusing the same event version, we need to add this temporary check
	if in.Snapshot.Customer.ID != "" {
		resetPayload.Customer = customerconvert.ToAPICustomer(in.Snapshot.Customer)
	}

	_, err = b.Notification.CreateEvent(ctx, notification.CreateEventInput{
		NamespacedModel: models.NamespacedModel{
			Namespace: in.Snapshot.Namespace.ID,
		},
		Annotations: annotations,
		Type:        notification.EventTypeEntitlementReset,
		Payload: notification.EventPayload{
			EventPayloadMeta: notification.EventPayloadMeta{
				Type: notification.EventTypeEntitlementReset,
			},
			EntitlementReset: &resetPayload,
		},
		RuleID:                   in.RuleID,
		HandlerDeduplicationHash: in.DedupeHash,
	})

	return err
}

// newEntitlementResetDedupeHash identifies the reset Event of one rule for one entitlement usage period.
// Every usage reset, manual or scheduled, starts a new current usage period at the reset time, so the
// period identifies the reset.
func newEntitlementResetDedupeHash(event snapshot.SnapshotEvent, ruleID string) string {
	currentUsagePeriod := lo.FromPtr(event.Entitlement.CurrentUsagePeriod)

	source := strings.Join([]string{
		ruleID,
		event.Namespace.ID,
		currentUsagePeriod.From.UTC().Format(time.RFC3339),
		currentUsagePeriod.To.UTC().Format(time.RFC3339),
		event.Subject.Key,
		event.Entitlement.ID,
		event.Feature.ID,
		lo.FromPtr(event.Entitlement.MeasureUsageFrom).UTC().Format(time.RFC3339),
	}, "/")

	return fmt.Sprintf("ereset_v1_%x", xxh3.HashString128(source).Bytes())
}
