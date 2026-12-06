package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/entsql"
	entschema "entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/alpacahq/alpacadecimal"

	"github.com/openmeterio/openmeter/pkg/framework/entutils"
)

// StreamingCache stores SUM/COUNT usage totals for bounded event-time ranges.
type StreamingCache struct {
	ent.Schema
}

func (StreamingCache) Mixin() []ent.Mixin {
	return []ent.Mixin{
		entutils.IDMixin{},
		entutils.NamespaceMixin{},
		entutils.TimeMixin{},
	}
}

func (StreamingCache) Fields() []ent.Field {
	return []ent.Field{
		field.String("identifier").NotEmpty().Immutable(),
		field.String("query_hash").NotEmpty().MaxLen(64).Immutable(),
		field.Time("from").Immutable(),
		field.Time("cached_event_time_to").
			Comment("Exclusive event-time end of the cached prefix."),
		field.Time("stored_at_cutoff"),
		field.Other("value", alpacadecimal.Decimal{}).
			SchemaType(map[string]string{dialect.Postgres: "numeric"}),
		field.Int64("version").Positive().Default(1),
	}
}

func (StreamingCache) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("namespace", "identifier", "query_hash", "from").
			Unique().
			StorageKey("streaming_cache_identity").
			Annotations(entsql.IndexWhere("deleted_at IS NULL")),
	}
}

func (StreamingCache) Annotations() []entschema.Annotation {
	return []entschema.Annotation{
		entsql.Annotation{Table: "streaming_cache"},
	}
}
