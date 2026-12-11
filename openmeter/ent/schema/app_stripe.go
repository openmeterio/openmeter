package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/entsql"
	entschema "entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"

	"github.com/openmeterio/openmeter/pkg/framework/entutils"
)

// AppStripe holds the schema definition for the AppStripe entity.
type AppStripe struct {
	ent.Schema
}

func (AppStripe) Mixin() []ent.Mixin {
	return []ent.Mixin{
		entutils.IDMixin{},
		entutils.NamespaceMixin{},
		entutils.TimeMixin{},
	}
}

func (AppStripe) Fields() []ent.Field {
	return []ent.Field{
		field.String("stripe_account_id").Immutable(),
		field.Bool("stripe_livemode").Immutable(),
		field.String("api_key").Optional().Nillable().NotEmpty().Sensitive(),
		// Counts the writes of the API key secret. Some secret stores keep the secret ID in api_key
		// unchanged when the key is rotated, so this is the only thing in the row that always changes.
		field.Int("api_key_generation").Default(1).Min(1),
		field.String("masked_api_key").NotEmpty(),
		field.String("stripe_webhook_id").NotEmpty(),
		field.String("webhook_secret").Optional().Nillable().NotEmpty().Sensitive(),
		field.Int("webhook_schema_version").Default(1).Min(1),
	}
}

func (AppStripe) Annotations() []entschema.Annotation {
	return []entschema.Annotation{
		entsql.Checks(map[string]string{
			"app_stripe_secret_lifecycle": `(deleted_at IS NULL AND api_key IS NOT NULL AND webhook_secret IS NOT NULL) OR (deleted_at IS NOT NULL AND api_key IS NULL AND webhook_secret IS NULL)`,
		}),
	}
}

func (AppStripe) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("namespace", "stripe_account_id", "stripe_livemode").
			Annotations(
				entsql.IndexWhere("deleted_at IS NULL"),
			).
			Unique(),
	}
}

func (AppStripe) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("customer_apps", AppStripeCustomer.Type).
			Annotations(entsql.OnDelete(entsql.Cascade)),
		// We need to set StorageKey instead of Field, othwerwise ent generate breaks.
		edge.To("app", App.Type).
			StorageKey(edge.Column("id")).
			Unique().
			Immutable().
			Annotations(entsql.OnDelete(entsql.Cascade)),
	}
}

// AppStripeCustomer holds the schema definition for the AppStripeCustomer entity.
type AppStripeCustomer struct {
	ent.Schema
}

func (AppStripeCustomer) Mixin() []ent.Mixin {
	return []ent.Mixin{
		entutils.NamespaceMixin{},
		entutils.TimeMixin{},
	}
}

func (AppStripeCustomer) Fields() []ent.Field {
	return []ent.Field{
		field.String("app_id").NotEmpty().Immutable().SchemaType(map[string]string{
			dialect.Postgres: "char(26)",
		}),
		field.String("customer_id").NotEmpty().Immutable().SchemaType(map[string]string{
			dialect.Postgres: "char(26)",
		}),
		field.String("stripe_customer_id").NotEmpty(),
		field.String("stripe_default_payment_method_id").Optional().Nillable(),
	}
}

func (AppStripeCustomer) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("namespace", "app_id", "customer_id").
			Annotations(
				entsql.IndexWhere("deleted_at IS NULL"),
			).
			Unique(),
		index.Fields("app_id", "stripe_customer_id").
			Annotations(
				entsql.IndexWhere("deleted_at IS NULL"),
			).
			Unique(),
	}
}

func (AppStripeCustomer) Edges() []ent.Edge {
	return []ent.Edge{
		// We don't add an edge to App as it would also point to the `app_id`` field.
		// This would make ent to generate both a SetAppID and a SetStripeAppID methods.
		// Where both methods are required to set but setting both errors out.
		// The App has the same ID as the StripeApp so it's simple to resolve.
		edge.From("stripe_app", AppStripe.Type).
			Ref("customer_apps").
			Field("app_id").
			Immutable().
			Required().
			Unique(),
		edge.To("customer", Customer.Type).
			Field("customer_id").
			Unique().
			Immutable().
			Required().
			Annotations(entsql.OnDelete(entsql.Cascade)),
	}
}

// AppStripeInvoiceGeneration counts how many times the Stripe invoice of an OpenMeter invoice had to be
// given up. The generation is part of the idempotency key of the Stripe invoice create request, so
// a new generation makes Stripe create a new invoice instead of replaying a stored response.
type AppStripeInvoiceGeneration struct {
	ent.Schema
}

func (AppStripeInvoiceGeneration) Mixin() []ent.Mixin {
	return []ent.Mixin{
		entutils.IDMixin{},
		entutils.NamespaceMixin{},
		entutils.TimeMixin{},
	}
}

func (AppStripeInvoiceGeneration) Fields() []ent.Field {
	return []ent.Field{
		field.String("invoice_id").NotEmpty().Immutable().SchemaType(map[string]string{
			dialect.Postgres: "char(26)",
		}),
		field.Int("generation").Default(0).NonNegative(),
	}
}

func (AppStripeInvoiceGeneration) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("namespace", "invoice_id").Unique(),
	}
}
