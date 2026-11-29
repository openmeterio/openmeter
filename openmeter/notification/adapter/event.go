package adapter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"

	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	channeldb "github.com/openmeterio/openmeter/openmeter/ent/db/notificationchannel"
	eventdb "github.com/openmeterio/openmeter/openmeter/ent/db/notificationevent"
	statusdb "github.com/openmeterio/openmeter/openmeter/ent/db/notificationeventdeliverystatus"
	ruledb "github.com/openmeterio/openmeter/openmeter/ent/db/notificationrule"
	"github.com/openmeterio/openmeter/openmeter/ent/db/predicate"
	"github.com/openmeterio/openmeter/openmeter/notification"
	"github.com/openmeterio/openmeter/openmeter/notification/internal/eventpayload"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination"
	"github.com/openmeterio/openmeter/pkg/sortx"
)

func EagerLoadRulesWithActiveChannels(at time.Time) func(query *entdb.NotificationRuleQuery) {
	return func(query *entdb.NotificationRuleQuery) {
		query.WithChannels(func(cq *entdb.NotificationChannelQuery) {
			cq.Where(
				channeldb.Disabled(false),
				channeldb.Or(
					channeldb.DeletedAtIsNil(),
					channeldb.DeletedAtGT(at),
				),
			)
		})
	}
}

func (a *adapter) eventQuery(expand *notification.EventExpand) *entdb.NotificationEventQuery {
	q := a.db.NotificationEvent.Query().WithRules(EagerLoadRulesWithActiveChannels(clock.Now()))
	if expand != nil && expand.DeliveryStatus {
		q.WithDeliveryStatuses()
	}

	return q
}

func (a *adapter) ListEvents(ctx context.Context, params notification.ListEventsInput) (pagination.Result[notification.Event], error) {
	fn := func(ctx context.Context, a *adapter) (pagination.Result[notification.Event], error) {
		query := a.eventQuery(params.Expand)

		if len(params.Namespaces) > 0 {
			query = query.Where(eventdb.NamespaceIn(params.Namespaces...))
		}

		query = filter.ApplyToQuery(query, params.ID, eventdb.FieldID)
		if params.Type != nil && !params.Type.IsEmpty() {
			query = query.Where(eventTypePredicate(eventdb.FieldType, params.Type))
		}

		query = filter.ApplyToQuery(query, params.CreatedAt, eventdb.FieldCreatedAt)
		query = filter.ApplyToQuery(query, params.RuleID, eventdb.FieldRuleID)

		// Both edge filters are existential: they match events that have at least one
		// matching delivery status / channel. Negation would silently invert to "has some
		// other status/channel", so ListEventsInput.Validate rejects it.
		var statusPreds []predicate.NotificationEventDeliveryStatus
		statusPreds = filter.ApplyToPredicate(statusPreds, toDBDeliveryStateFilter(params.DeliveryStatus), statusdb.FieldState)
		if len(statusPreds) > 0 {
			query = query.Where(eventdb.HasDeliveryStatusesWith(statusPreds...))
		}

		var channelPreds []predicate.NotificationChannel
		channelPreds = filter.ApplyToPredicate(channelPreds, params.ChannelID, channeldb.FieldID)
		if len(channelPreds) > 0 {
			query = query.Where(eventdb.HasRulesWith(ruledb.HasChannelsWith(channelPreds...)))
		}

		annotationPreds, err := eventAnnotationPredicates(params)
		if err != nil {
			return pagination.Result[notification.Event]{}, err
		}

		query = query.Where(annotationPreds...)

		if len(params.DeduplicationHashes) > 0 {
			query = query.Where(func(s *sql.Selector) {
				// Match whole JSON objects so PostgreSQL can use the annotations GIN index.
				// Balance threshold hashes (bsnap_) live only under the legacy key. Checking
				// one key per hash keeps the balance lookup on the same query plan as before.
				matches := make([]*sql.Predicate, 0, len(params.DeduplicationHashes))
				for _, hash := range params.DeduplicationHashes {
					key := notification.AnnotationEventDedupeHash
					if strings.HasPrefix(hash, "bsnap_") {
						key = notification.AnnotationBalanceEventDedupeHash
					}

					matches = append(matches, sqljson.ValueContains(s.C(eventdb.FieldAnnotations), map[string]string{
						key: hash,
					}))
				}

				s.Where(sql.Or(matches...))
			})
		}

		query = query.Where(deprecatedEventPredicates(params)...)

		if !params.NextAttemptBefore.IsZero() {
			query = query.Where(eventdb.HasDeliveryStatusesWith(
				statusdb.StateNotIn(toDBEventDeliveryStatusStates(notification.EventDeliveryStatusStateSuccess, notification.EventDeliveryStatusStateFailed)...),
				statusdb.Or(
					statusdb.NextAttemptAtIsNil(),
					statusdb.NextAttemptAtLTE(params.NextAttemptBefore.UTC()),
				),
			))
		}

		sortOrder := sortx.OrderDesc
		if !params.Order.IsDefaultValue() {
			sortOrder = params.Order
		}

		order := entutils.GetOrdering(sortOrder)

		switch params.OrderBy {
		case notification.OrderByCreatedAt:
			query = query.Order(eventdb.ByCreatedAt(order...), eventdb.ByID(order...))
		case notification.OrderByType:
			query = query.Order(byLegacyEventType(eventdb.FieldType, sortOrder), eventdb.ByID(order...))
		case notification.OrderByID:
			fallthrough
		default:
			query = query.Order(eventdb.ByID(order...))
		}

		response := pagination.Result[notification.Event]{
			Page: params.Page,
		}

		paged, err := query.Paginate(ctx, params.Page)
		if err != nil {
			return response, err
		}

		result := make([]notification.Event, 0, len(paged.Items))
		for _, eventRow := range paged.Items {
			if eventRow == nil {
				a.logger.WarnContext(ctx, "invalid query result: nil notification event received")
				continue
			}

			event, err := EventFromDBEntity(*eventRow)
			if err != nil {
				return response, fmt.Errorf("failed to get notification events: %w", err)
			}

			result = append(result, *event)
		}

		response.TotalCount = paged.TotalCount
		response.Items = result

		return response, nil
	}

	return entutils.TransactingRepo(ctx, a, fn)
}

func (a *adapter) GetEvent(ctx context.Context, params notification.GetEventInput) (*notification.Event, error) {
	fn := func(ctx context.Context, a *adapter) (*notification.Event, error) {
		query := a.eventQuery(params.Expand).Where(eventdb.NamespaceEQ(params.Namespace), eventdb.IDEQ(params.ID))

		eventRow, err := query.First(ctx)
		if err != nil {
			if entdb.IsNotFound(err) {
				return nil, notification.NotFoundError{
					NamespacedID: models.NamespacedID{
						Namespace: params.Namespace,
						ID:        params.ID,
					},
				}
			}

			return nil, fmt.Errorf("failed to get notification event: %w", err)
		}

		if eventRow == nil {
			return nil, errors.New("invalid query response: nil notification event received")
		}

		event, err := EventFromDBEntity(*eventRow)
		if err != nil {
			return nil, fmt.Errorf("failed to get notification event: %w", err)
		}

		return event, nil
	}

	return entutils.TransactingRepo(ctx, a, fn)
}

func (a *adapter) CreateEvent(ctx context.Context, params notification.CreateEventInput) (*notification.Event, error) {
	if err := params.Validate(); err != nil {
		return nil, fmt.Errorf("invalid create event input: %w", err)
	}

	fn := func(ctx context.Context, a *adapter) (*notification.Event, error) {
		payloadJSON, err := eventpayload.ToDBRawMessage(params.Payload)
		if err != nil {
			return nil, fmt.Errorf("failed to serialize notification event payload: %w", err)
		}

		// TODO(notification-v4): keep writing a Rule reference until Rule-free
		// Events are supported by readers, API mappings, and reconciliation.
		query := a.db.NotificationEvent.Create().
			SetType(toDBEventType(params.Type)).
			SetNamespace(params.Namespace).
			SetRuleID(params.RuleID).
			SetPayload(payloadJSON).
			SetAnnotations(params.Annotations)

		eventRow, err := query.Save(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to create notification event: %w", err)
		}

		if eventRow == nil {
			return nil, errors.New("invalid query response: nil notification event received")
		}

		ruleQuery := a.db.NotificationRule.Query().
			Where(ruledb.Namespace(params.Namespace)).
			Where(ruledb.ID(params.RuleID)).
			Where(ruledb.Or(
				ruledb.DeletedAtIsNil(),
				ruledb.DeletedAtGT(clock.Now()),
			)).
			WithChannels(EagerLoadActiveChannels(clock.Now()))

		ruleRow, err := ruleQuery.First(ctx)
		if err != nil {
			if entdb.IsNotFound(err) {
				return nil, notification.NotFoundError{
					NamespacedID: models.NamespacedID{
						Namespace: params.Namespace,
						ID:        params.RuleID,
					},
				}
			}

			return nil, fmt.Errorf("failed to fetch notification rule: %w", err)
		}

		if ruleRow == nil {
			return nil, errors.New("invalid query result: nil notification rule received")
		}

		eventRow.Edges.Rules = ruleRow

		if _, err = ruleRow.Edges.ChannelsOrErr(); err != nil {
			return nil, fmt.Errorf("invalid query result: failed to load notification channels for rule: %w", err)
		}

		// Create delivery statuses for each channel
		if len(ruleRow.Edges.Channels) > 0 {
			statusBulkQuery := make([]*entdb.NotificationEventDeliveryStatusCreate, 0, len(ruleRow.Edges.Channels))

			for _, channel := range ruleRow.Edges.Channels {
				if channel == nil {
					a.logger.WarnContext(ctx, "invalid query result: nil channel received")
					continue
				}

				q := a.db.NotificationEventDeliveryStatus.Create().
					SetNamespace(params.Namespace).
					SetEventID(eventRow.ID).
					SetChannelID(channel.ID).
					SetState(toDBDeliveryState(notification.EventDeliveryStatusStatePending)).
					AddEvents(eventRow)

				statusBulkQuery = append(statusBulkQuery, q)
			}

			statusQuery := a.db.NotificationEventDeliveryStatus.CreateBulk(statusBulkQuery...)

			statusRows, err := statusQuery.Save(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to save notification event: %w", err)
			}

			eventRow.Edges.DeliveryStatuses = statusRows
		}

		event, err := EventFromDBEntity(*eventRow)
		if err != nil {
			return nil, fmt.Errorf("failed to cast notification event: %w", err)
		}

		return event, nil
	}

	return entutils.TransactingRepo(ctx, a, fn)
}

// deprecatedEventPredicates serves the v1 list parameters of ListEventsInput. Subjects
// and Features match either the key or the id annotation for every listed value.
func deprecatedEventPredicates(params notification.ListEventsInput) []predicate.NotificationEvent {
	var preds []predicate.NotificationEvent

	if len(params.Events) > 0 {
		preds = append(preds, eventdb.IDIn(params.Events...))
	}

	if !params.From.IsZero() {
		preds = append(preds, eventdb.CreatedAtGTE(params.From.UTC()))
	}

	if !params.To.IsZero() {
		preds = append(preds, eventdb.CreatedAtLTE(params.To.UTC()))
	}

	if len(params.DeliveryStatusStates) > 0 {
		states := toDBEventDeliveryStatusStates(params.DeliveryStatusStates...)
		preds = append(preds, eventdb.HasDeliveryStatusesWith(statusdb.StateIn(states...)))
	}

	if len(params.Features) > 0 {
		preds = append(preds, eventdb.Or(
			entutils.JSONBIn(eventdb.FieldAnnotations, notification.AnnotationEventFeatureKey, params.Features),
			entutils.JSONBIn(eventdb.FieldAnnotations, notification.AnnotationEventFeatureID, params.Features),
		))
	}

	if len(params.Subjects) > 0 {
		preds = append(preds, eventdb.Or(
			entutils.JSONBIn(eventdb.FieldAnnotations, notification.AnnotationEventSubjectKey, params.Subjects),
			entutils.JSONBIn(eventdb.FieldAnnotations, notification.AnnotationEventSubjectID, params.Subjects),
		))
	}

	if len(params.Rules) > 0 {
		preds = append(preds, eventdb.RuleIDIn(params.Rules...))
	}

	if len(params.Channels) > 0 {
		preds = append(preds, eventdb.HasRulesWith(ruledb.HasChannelsWith(channeldb.IDIn(params.Channels...))))
	}

	return preds
}

// Subject and feature predicates resolve against keys of the annotations JSONB column
// rather than real columns.
func eventAnnotationPredicates(params notification.ListEventsInput) ([]predicate.NotificationEvent, error) {
	var preds []predicate.NotificationEvent

	add := func(p func(*sql.Selector), err error) error {
		if err != nil {
			return err
		}

		if p != nil {
			preds = append(preds, p)
		}

		return nil
	}

	if params.SubjectKey != nil {
		if err := add(entutils.JSONBFilterString(eventdb.FieldAnnotations, notification.AnnotationEventSubjectKey, *params.SubjectKey)); err != nil {
			return nil, err
		}
	}

	if params.SubjectID != nil {
		if err := add(entutils.JSONBFilterULID(eventdb.FieldAnnotations, notification.AnnotationEventSubjectID, *params.SubjectID)); err != nil {
			return nil, err
		}
	}

	if params.FeatureKey != nil {
		if err := add(entutils.JSONBFilterString(eventdb.FieldAnnotations, notification.AnnotationEventFeatureKey, *params.FeatureKey)); err != nil {
			return nil, err
		}
	}

	if params.FeatureID != nil {
		if err := add(entutils.JSONBFilterULID(eventdb.FieldAnnotations, notification.AnnotationEventFeatureID, *params.FeatureID)); err != nil {
			return nil, err
		}
	}

	return preds, nil
}
