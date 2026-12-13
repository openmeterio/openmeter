package schema

import (
	"database/sql/driver"
	"encoding/json"
	"math"

	"entgo.io/ent"
	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"

	"github.com/openmeterio/openmeter/openmeter/notification"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/models"
)

type NotificationChannel struct {
	ent.Schema
}

func (NotificationChannel) Mixin() []ent.Mixin {
	return []ent.Mixin{
		entutils.IDMixin{},
		entutils.NamespaceMixin{},
		entutils.TimeMixin{},
		entutils.AnnotationsMixin{},
		entutils.MetadataMixin{},
	}
}

func (NotificationChannel) Fields() []ent.Field {
	return []ent.Field{
		field.String("type").
			GoType(notification.ChannelType("")).
			ValueScanner(ChannelTypeValueScanner).
			NotEmpty().
			Immutable(),
		field.String("name").
			NotEmpty(),
		field.Bool("disabled").
			Default(false).
			Optional(),
		field.String("config").
			GoType(json.RawMessage{}).
			ValueScanner(entutils.JSONStringValueScanner[json.RawMessage]()).
			SchemaType(map[string]string{
				dialect.Postgres: "jsonb",
			}),
		field.String("event_type_filter").
			GoType([]string{}).
			ValueScanner(entutils.JSONStringValueScanner[[]string]()).
			SchemaType(map[string]string{
				dialect.Postgres: "jsonb",
			}).
			Optional().
			Comment("Unique resolved event types for V4 routing; inactive during migration Phase 1."),
		field.String("provider_data").
			GoType(map[string]map[string]string{}).
			ValueScanner(entutils.JSONStringValueScanner[map[string]map[string]string]()).
			SchemaType(map[string]string{
				dialect.Postgres: "jsonb",
			}).
			Optional().
			Comment("Provider-owned operational data for V4."),
		// TODO(notification-v4): activate generation tracking and reconciliation
		// only after all writers support them; legacy updates preserve these fields.
		field.Int("generation").
			Min(1).
			Max(math.MaxInt32).
			Default(1).
			SchemaType(map[string]string{
				dialect.Postgres: "integer",
			}).
			Comment("Desired-state generation for V4; inactive during migration Phase 1."),
		field.String("reconcile_status").
			GoType(notification.ChannelReconcileStatus("")).
			Validate(func(status string) error {
				return notification.ChannelReconcileStatus(status).Validate()
			}).
			Default(string(notification.ChannelReconcileStatusUnknown)).
			SchemaType(map[string]string{
				dialect.Postgres: "text",
			}).
			Comment("Channel reconciliation status for V4; unknown until provider adoption."),
		field.Time("reconcile_next_at").
			Optional().
			Nillable().
			Comment("Scheduled Channel reconciliation time for V4; inactive during migration Phase 1."),
	}
}

func (NotificationChannel) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("rules", NotificationRule.Type),
	}
}

func (NotificationChannel) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("namespace", "id"),
		index.Fields("namespace", "type"),
	}
}

type NotificationRule struct {
	ent.Schema
}

func (NotificationRule) Mixin() []ent.Mixin {
	return []ent.Mixin{
		entutils.IDMixin{},
		entutils.NamespaceMixin{},
		entutils.TimeMixin{},
		entutils.AnnotationsMixin{},
		entutils.MetadataMixin{},
	}
}

func (NotificationRule) Fields() []ent.Field {
	return []ent.Field{
		field.Int("revision").
			Min(1).
			Max(math.MaxInt32).
			Default(1).
			SchemaType(map[string]string{dialect.Postgres: "integer"}).
			Comment("Rule revision for V4, incremented by all Rule update writers; existing Rules start at 1."),
		field.String("type").
			Immutable().
			Comment("The event type emitted by the Rule."),
		field.String("name").
			NotEmpty().
			Comment("The name of the rule"),
		field.Bool("disabled").
			Default(false).
			Optional().
			Comment("Whether the rule is disabled or not"),
		field.String("config").
			GoType(json.RawMessage{}).
			ValueScanner(entutils.JSONStringValueScanner[json.RawMessage]()).
			SchemaType(map[string]string{
				dialect.Postgres: "jsonb",
			}),
	}
}

func (NotificationRule) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("channels", NotificationChannel.Type).
			Ref("rules"),
		// Keep Rule deletion from clearing historical Event references.
		edge.To("events", NotificationEvent.Type).
			Annotations(entsql.OnDelete(entsql.NoAction)),
	}
}

func (NotificationRule) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("namespace", "id"),
		index.Fields("namespace", "type"),
	}
}

type NotificationEvent struct {
	ent.Schema
}

func (NotificationEvent) Mixin() []ent.Mixin {
	return []ent.Mixin{
		entutils.IDMixin{},
		entutils.NamespaceMixin{},
		entutils.AnnotationsMixin{},
	}
}

func (NotificationEvent) Fields() []ent.Field {
	return []ent.Field{
		field.Time("created_at").
			Default(clock.Now).
			Immutable(),
		field.String("type").
			Immutable().
			Comment("The notification event type."),
		// TODO(notification-v4): current creation paths still require a Rule;
		// allow Rule-free writes only after readers and reconciliation support them.
		field.String("rule_id").
			Optional().
			Immutable().
			SchemaType(map[string]string{
				dialect.Postgres: "char(26)",
			}),
		field.String("payload").
			GoType(json.RawMessage{}).
			ValueScanner(entutils.JSONStringValueScanner[json.RawMessage]()).
			SchemaType(map[string]string{
				dialect.Postgres: "jsonb",
			}),
		// TODO(notification-v4): populate only with the Rule state evaluated by
		// the producer; the current Rule cannot reconstruct a historical snapshot.
		field.String("rule_snapshot").
			GoType(json.RawMessage{}).
			ValueScanner(entutils.JSONStringValueScanner[json.RawMessage]()).
			Optional().
			Immutable().
			SchemaType(map[string]string{
				dialect.Postgres: "jsonb",
			}),
		field.String("provider_data").
			GoType(map[string]map[string]string{}).
			ValueScanner(entutils.JSONStringValueScanner[map[string]map[string]string]()).
			SchemaType(map[string]string{
				dialect.Postgres: "jsonb",
			}).
			Optional().
			Comment("Provider-owned operational data for V4."),
	}
}

func (NotificationEvent) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("delivery_statuses", NotificationEventDeliveryStatus.Type).
			Ref("events"),
		edge.From("rules", NotificationRule.Type).
			Ref("events").
			Field("rule_id").
			Unique().
			Immutable(),
	}
}

func (NotificationEvent) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("namespace", "id"),
		index.Fields("namespace", "type"),
		// Event lists are newest first within a namespace; id breaks ties so
		// cursor pages stay stable when events share a timestamp.
		index.Fields("namespace", "created_at", "id"),
	}
}

type NotificationEventDeliveryStatus struct {
	ent.Schema
}

func (NotificationEventDeliveryStatus) Mixin() []ent.Mixin {
	return []ent.Mixin{
		entutils.IDMixin{},
		entutils.NamespaceMixin{},
		entutils.AnnotationsMixin{},
	}
}

func (NotificationEventDeliveryStatus) Fields() []ent.Field {
	return []ent.Field{
		field.Time("created_at").
			Default(clock.Now).
			Immutable(),
		field.Time("updated_at").
			Default(clock.Now).
			UpdateDefault(clock.Now),
		field.String("event_id").
			NotEmpty().
			Immutable(),
		field.String("channel_id").
			NotEmpty().
			Immutable(),
		field.String("state").
			Default("pending"),
		// TODO(notification-v4): enable resend increments only after all writers
		// can maintain this baseline; it does not reconstruct historical resends.
		field.Int("dispatch_generation").
			Min(1).
			Max(math.MaxInt32).
			Default(1).
			SchemaType(map[string]string{dialect.Postgres: "integer"}).
			Comment("Dispatch generation for V4; inactive during migration Phase 1."),
		field.Time("dispatch_queued_at").
			Optional().
			Nillable().
			Comment("Time the current dispatch was queued. Includes time spent waiting for Channel synchronization."),
		field.String("reason").
			Optional(),
		field.Time("next_attempt_at").
			Optional().
			Nillable(),
		field.String("attempts").
			GoType(json.RawMessage{}).
			ValueScanner(entutils.JSONStringValueScanner[json.RawMessage]()).
			SchemaType(map[string]string{dialect.Postgres: "jsonb"}).
			Optional(),
		field.String("provider_data").
			GoType(map[string]map[string]string{}).
			ValueScanner(entutils.JSONStringValueScanner[map[string]map[string]string]()).
			SchemaType(map[string]string{
				dialect.Postgres: "jsonb",
			}).
			Optional().
			Comment("Provider-owned operational data for V4."),
	}
}

func (NotificationEventDeliveryStatus) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("events", NotificationEvent.Type),
	}
}

func (NotificationEventDeliveryStatus) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("namespace", "id"),
		index.Fields("namespace", "event_id", "channel_id").Unique().StorageKey("notification_delivery_destination_unique"),
		index.Fields("namespace", "state"),
		index.Fields("namespace", "state", "next_attempt_at"),
	}
}

// TODO(notification-v4): remove the uppercase read mapping after all legacy
// writers are retired and existing Channel types have been backfilled.
var ChannelTypeValueScanner = field.ValueScannerFunc[notification.ChannelType, *sql.NullString]{
	V: func(channelType notification.ChannelType) (driver.Value, error) {
		return string(channelType), nil
	},
	S: func(value *sql.NullString) (notification.ChannelType, error) {
		if value == nil || !value.Valid {
			return "", nil
		}

		if value.String == "WEBHOOK" {
			return notification.ChannelTypeWebhook, nil
		}

		return notification.ChannelType(value.String), nil
	},
}

var AnnotationsValueScanner = field.ValueScannerFunc[models.Annotations, *sql.NullString]{
	V: func(annotations models.Annotations) (driver.Value, error) {
		b, err := json.Marshal(annotations)
		if err != nil {
			return nil, err
		}

		return string(b), nil
	},
	S: func(ns *sql.NullString) (models.Annotations, error) {
		var annotations models.Annotations
		if ns == nil || !ns.Valid {
			return annotations, nil
		}

		if err := json.Unmarshal([]byte(ns.String), &annotations); err != nil {
			return nil, err
		}

		return annotations, nil
	},
}
