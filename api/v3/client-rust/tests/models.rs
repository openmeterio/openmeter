//! How the generated models read and write JSON, and what their `Debug` output shows.

mod common;

use std::collections::BTreeMap;

use chrono::{DateTime, Utc};
use common::meter;
use openmeter_sdk::models::{
    AppCustomerData, AppStripeCreateCheckoutSessionResult,
    AppStripeCreateCustomerPortalSessionResult, CreateNotificationChannelRequest,
    CustomerOrReference, EntitlementAccessQueryErrorCode, Event, FeatureLLMUnitCost,
    InstallAppRequest, InstallAppStripeWithApiKey, Meter, MeterAggregation, MeterQueryResult,
    NotificationBalanceThreshold, NotificationChannel, NotificationEventDeliveryAttemptResponse,
    NotificationEventV1PriceTier, PageMeta, Party, Price, PriceFlat, PriceFree, RateCardDiscounts,
    SubscriptionCreateTiming, SubscriptionCreateTimingEnum, SubscriptionOrReference,
    UpdateAppStripeRequest, UpdateBillingNotificationChannelRequest, UpsertTaxCodeRequest,
};
use serde_json::{Value, json};

#[test]
fn unknown_fields_are_ignored() {
    let mut value = meter("m1");
    value["added_later"] = json!({"nested": [1, 2]});
    let meter: Meter = serde_json::from_value(value).unwrap();
    assert_eq!(meter.id, "m1");
    assert_eq!(meter.aggregation, MeterAggregation::Sum);
    assert_eq!(meter.description, None);
}

#[test]
fn an_unknown_enum_value_is_kept() {
    let aggregation: MeterAggregation = serde_json::from_value(json!("p99")).unwrap();
    assert!(matches!(aggregation, MeterAggregation::Unrecognized(_)));
    assert_eq!(aggregation.as_str(), "p99");
    assert_eq!(serde_json::to_value(&aggregation).unwrap(), json!("p99"));

    assert_eq!(
        MeterAggregation::from("unique_count"),
        MeterAggregation::UniqueCount
    );
    assert_eq!(MeterAggregation::UniqueCount.to_string(), "unique_count");
    assert_eq!(
        serde_json::to_value(MeterAggregation::Sum).unwrap(),
        json!("sum")
    );
}

#[test]
fn the_value_unknown_is_a_variant_of_its_own() {
    let code: EntitlementAccessQueryErrorCode = serde_json::from_value(json!("unknown")).unwrap();
    assert_eq!(code, EntitlementAccessQueryErrorCode::Unknown);
    let other: EntitlementAccessQueryErrorCode =
        serde_json::from_value(json!("rate_limited")).unwrap();
    assert!(matches!(
        other,
        EntitlementAccessQueryErrorCode::Unrecognized(_)
    ));
    assert_eq!(other.as_str(), "rate_limited");
}

#[test]
fn a_union_variant_writes_and_reads_its_tag() {
    let price = Price::from(PriceFlat::new("10"));
    let value = serde_json::to_value(&price).unwrap();
    assert_eq!(value, json!({"type": "flat", "amount": "10"}));
    assert_eq!(serde_json::from_value::<Price>(value).unwrap(), price);

    assert_eq!(
        serde_json::to_value(PriceFree::new()).unwrap(),
        json!({"type": "free"})
    );
    let free: Price = serde_json::from_value(json!({"type": "free", "added_later": true})).unwrap();
    assert_eq!(free, Price::from(PriceFree::new()));
}

#[test]
fn an_unknown_union_variant_is_kept_with_its_fields() {
    let value = json!({"type": "auction", "floor": "1", "api_key": "sk_live_1"});
    let price: Price = serde_json::from_value(value.clone()).unwrap();
    let Price::Unrecognized(variant) = &price else {
        panic!("expected the fallback variant, got {price:?}");
    };
    assert_eq!(variant.as_value(), &value);
    assert_eq!(serde_json::to_value(&price).unwrap(), value);

    let debug = format!("{price:?}");
    assert!(
        debug.contains("api_key") && !debug.contains("sk_live_1"),
        "{debug}"
    );
}

#[test]
fn an_unknown_value_of_a_field_with_one_known_value_is_kept() {
    let value = json!({"flat_price": {"type": "volume", "amount": "7"}, "unit_price": null});
    let tier: NotificationEventV1PriceTier = serde_json::from_value(value.clone()).unwrap();
    assert_eq!(serde_json::to_value(&tier).unwrap(), value);
}

#[test]
fn a_union_without_its_tag_is_refused() {
    let error = serde_json::from_value::<Price>(json!({"amount": "10"})).unwrap_err();
    assert!(
        error.to_string().contains("missing field `type`"),
        "{error}"
    );
    assert!(serde_json::from_value::<Price>(json!({"type": 5})).is_err());
    // A known tag whose fields do not fit is an error, not an unknown variant.
    assert!(serde_json::from_value::<Price>(json!({"type": "flat"})).is_err());
}

#[test]
fn a_union_told_apart_by_shape_takes_the_member_that_fits() {
    let at: DateTime<Utc> = "2026-03-01T10:00:00Z".parse().unwrap();
    let cases = [
        (
            json!("2026-03-01T10:00:00Z"),
            SubscriptionCreateTiming::DateTime(at),
        ),
        (
            json!("immediate"),
            SubscriptionCreateTimingEnum::Immediate.into(),
        ),
        (
            json!("next_billing_cycle"),
            SubscriptionCreateTimingEnum::from("next_billing_cycle").into(),
        ),
    ];
    for (value, expected) in cases {
        let timing: SubscriptionCreateTiming = serde_json::from_value(value.clone()).unwrap();
        assert_eq!(timing, expected);
        assert_eq!(serde_json::to_value(&timing).unwrap(), value);
    }
    let odd: SubscriptionCreateTiming = serde_json::from_value(json!({"after": "P1D"})).unwrap();
    assert!(
        matches!(odd, SubscriptionCreateTiming::Unrecognized(_)),
        "{odd:?}"
    );
}

#[test]
fn read_only_properties_are_read_but_not_sent() {
    let party: Party =
        serde_json::from_value(json!({"id": "01G65Z755AFWAKHE12NY0CQ9FH", "name": "Acme"}))
            .unwrap();
    assert_eq!(party.id.as_deref(), Some("01G65Z755AFWAKHE12NY0CQ9FH"));
    assert_eq!(
        serde_json::to_value(&party).unwrap(),
        json!({"name": "Acme"})
    );

    let unit_cost: FeatureLLMUnitCost = serde_json::from_value(json!({
        "provider": "openai",
        "pricing": {"input_per_token": "0.1", "output_per_token": "0.2"},
    }))
    .unwrap();
    assert_eq!(
        unit_cost
            .pricing
            .as_ref()
            .map(|pricing| pricing.input_per_token.as_str()),
        Some("0.1")
    );
    assert_eq!(
        serde_json::to_value(&unit_cost).unwrap(),
        json!({"type": "llm", "provider": "openai"})
    );
}

#[test]
fn debug_output_leaves_credentials_out() {
    let headers = BTreeMap::from([(
        "Authorization".to_owned(),
        "Bearer header_s3cr3t".to_owned(),
    )]);
    // The address of a chat tool's incoming webhook has its token in the path.
    let hook = "https://hooks.example.invalid/services/T000/url_s3cr3t";
    let channel = CreateNotificationChannelRequest::new("hook", "webhook", hook)
        .signing_secret("whsec_s3cr3t")
        .custom_headers(headers);
    let changed = UpdateBillingNotificationChannelRequest::new("hook", "webhook", hook)
        .signing_secret("whsec_s3cr3t");
    let install = InstallAppRequest::from(InstallAppStripeWithApiKey::new(
        "Stripe",
        true,
        "sk_live_s3cr3t",
    ));
    let update = UpdateAppStripeRequest::new("Stripe").secret_api_key("sk_live_s3cr3t");
    let received: NotificationChannel = serde_json::from_value(json!({
        "id": "c1",
        "name": "hook",
        "type": "webhook",
        "url": hook,
        "created_at": "2026-01-01T00:00:00Z",
        "updated_at": "2026-01-01T00:00:00Z",
        "signing_secret": "whsec_s3cr3t",
        "custom_headers": {"Authorization": "Bearer header_s3cr3t"},
    }))
    .unwrap();
    let attempt: NotificationEventDeliveryAttemptResponse = serde_json::from_value(
        json!({"status_code": 200, "body": "", "duration_ms": 12, "url": hook}),
    )
    .unwrap();
    let portal: AppStripeCreateCustomerPortalSessionResult = serde_json::from_value(json!({
        "id": "bps_1",
        "stripe_customer_id": "cus_1",
        "configuration_id": "bpc_1",
        "livemode": false,
        "created_at": "2026-01-01T00:00:00Z",
        "return_url": "https://example.invalid/account",
        "locale": "en",
        "url": "https://billing.stripe.com/p/session/portal_s3cr3t",
    }))
    .unwrap();
    let session: AppStripeCreateCheckoutSessionResult = serde_json::from_value(json!({
        "customer_id": "c1",
        "stripe_customer_id": "cus_1",
        "session_id": "cs_1",
        "setup_intent_id": "seti_1",
        "client_secret": "seti_1_s3cr3t",
        "url": "https://checkout.stripe.com/c/pay/session_s3cr3t",
        "created_at": "2026-01-01T00:00:00Z",
        "mode": "setup",
    }))
    .unwrap();

    let debug = [
        format!("{channel:?}"),
        format!("{install:?}"),
        format!("{update:?}"),
        format!("{received:?}"),
        format!("{session:?}"),
        format!("{changed:?}"),
        format!("{attempt:?}"),
        format!("{portal:?}"),
    ];
    for output in &debug {
        assert!(!output.contains("s3cr3t"), "{output}");
        assert!(output.contains("[redacted]"), "{output}");
    }
    assert!(debug[0].contains("name: \"hook\""), "{}", debug[0]);
    assert!(debug[4].contains("cs_1"));

    // Only Debug is redacted. The values are still sent.
    let sent = serde_json::to_string(&channel).unwrap() + &serde_json::to_string(&install).unwrap();
    assert!(
        sent.contains("whsec_s3cr3t")
            && sent.contains("header_s3cr3t")
            && sent.contains("sk_live_s3cr3t")
            && sent.contains("url_s3cr3t")
    );
}

#[test]
fn a_whole_object_that_cannot_be_read_is_an_error_and_not_a_reference() {
    let whole = json!({
        "id": "c1",
        "name": "Acme",
        "key": "acme",
        "created_at": "2026-01-01T00:00:00Z",
        "updated_at": "2026-01-01T00:00:00Z",
        "added_later": true,
    });
    let read: CustomerOrReference = serde_json::from_value(whole.clone()).unwrap();
    let CustomerOrReference::Customer(customer) = &read else {
        panic!("expected the whole customer, got {read:?}");
    };
    assert_eq!(customer.name, "Acme");

    let mut broken = whole;
    broken["created_at"] = json!("yesterday");
    assert!(serde_json::from_value::<CustomerOrReference>(broken).is_err());
}

#[test]
fn an_object_without_every_required_field_of_the_whole_object_is_a_reference() {
    for value in [
        json!({"id": "c1", "added_later": true}),
        json!({"id": "c1", "name": "Acme"}),
    ] {
        let reference: CustomerOrReference = serde_json::from_value(value).unwrap();
        assert!(
            matches!(&reference, CustomerOrReference::CustomerReference(found) if found.id == "c1"),
            "{reference:?}"
        );
        assert_eq!(
            serde_json::to_value(&reference).unwrap(),
            json!({"id": "c1"})
        );
    }

    let subscription: SubscriptionOrReference = serde_json::from_value(json!({
        "id": "s1",
        "phase": {"id": "p1", "item": {"id": "i1"}},
        "status": "active",
    }))
    .unwrap();
    assert!(
        matches!(
            &subscription,
            SubscriptionOrReference::SubscriptionReference(found) if found.id == "s1"
        ),
        "{subscription:?}"
    );
}

#[test]
fn a_value_that_is_neither_the_object_nor_its_reference_is_kept() {
    for odd in [
        json!("c1"),
        json!(["c1"]),
        json!({"added_later": true}),
        json!({"id": 1}),
    ] {
        let read: CustomerOrReference = serde_json::from_value(odd.clone()).unwrap();
        assert!(
            matches!(read, CustomerOrReference::Unrecognized(_)),
            "{read:?}"
        );
        assert_eq!(serde_json::to_value(&read).unwrap(), odd);
    }
}

#[test]
fn a_page_count_written_as_a_whole_float_is_read() {
    let meta: PageMeta =
        serde_json::from_value(json!({"number": 2.0, "size": 10, "total": 25.0})).unwrap();
    assert_eq!((meta.number, meta.size, meta.total), (2, 10, 25));
    let largest = json!({"number": 1, "size": 1, "total": u64::MAX});
    assert_eq!(
        serde_json::from_value::<PageMeta>(largest).unwrap().total,
        u64::MAX
    );

    // From 2^53 on, a float may stand for more than one whole number.
    let largest_float = json!({"number": 1, "size": 1, "total": 9007199254740991.0});
    assert_eq!(
        serde_json::from_value::<PageMeta>(largest_float)
            .unwrap()
            .total,
        9007199254740991
    );
    for total in [
        json!(2.5),
        json!(-1),
        json!("25"),
        json!(9007199254740992.0),
        json!(1.8446744073709552e19),
        json!(1e300),
        Value::Null,
    ] {
        let value = json!({"number": 1, "size": 10, "total": total});
        assert!(serde_json::from_value::<PageMeta>(value).is_err());
    }
}

#[test]
fn a_required_field_with_a_default_is_filled_in_by_new() {
    let event = Event::new("e1", "my-app", "prompt", "customer-1");
    assert_eq!(
        serde_json::to_value(&event).unwrap(),
        json!({
            "id": "e1",
            "source": "my-app",
            "specversion": "1.0",
            "type": "prompt",
            "subject": "customer-1",
        })
    );
    assert_eq!(event.specversion("1.1").specversion, "1.1");
}

#[test]
fn nan_and_infinity_are_refused() {
    for value in [f64::NAN, f64::INFINITY, f64::NEG_INFINITY] {
        let required = NotificationBalanceThreshold::new("balance_value", value);
        let error = serde_json::to_string(&required).unwrap_err();
        assert!(
            error
                .to_string()
                .contains("NaN and infinity cannot be sent"),
            "{error}"
        );
        let optional = RateCardDiscounts::new().percentage(value);
        assert!(serde_json::to_string(&optional).is_err());
    }
    assert_eq!(
        serde_json::to_value(NotificationBalanceThreshold::new("balance_value", 1.5)).unwrap(),
        json!({"type": "balance_value", "value": 1.5})
    );
    assert_eq!(
        serde_json::to_value(RateCardDiscounts::new().percentage(10.0)).unwrap(),
        json!({"percentage": 10.0})
    );
    assert_eq!(
        serde_json::to_value(RateCardDiscounts::new()).unwrap(),
        json!({})
    );
}

#[test]
fn an_explicit_null_differs_from_an_absent_field() {
    assert_eq!(
        serde_json::to_value(AppCustomerData::new()).unwrap(),
        json!({})
    );
    let cleared = AppCustomerData::new().stripe(None);
    assert_eq!(
        serde_json::to_value(&cleared).unwrap(),
        json!({"stripe": null})
    );

    let read: AppCustomerData = serde_json::from_value(json!({"stripe": null})).unwrap();
    assert_eq!(read, cleared);
    let absent: AppCustomerData = serde_json::from_value(json!({})).unwrap();
    assert_eq!(absent.stripe, None);
}

#[test]
fn a_required_list_or_map_written_as_null_is_read_as_empty() {
    // The Go server writes a list or map that it never filled as null.
    let row = json!({
        "value": "1",
        "from": "2026-01-01T00:00:00Z",
        "to": "2026-01-02T00:00:00Z",
        "dimensions": null,
    });
    let result: MeterQueryResult = serde_json::from_value(json!({"data": [row]})).unwrap();
    assert!(result.data[0].dimensions.is_empty());
    let result: MeterQueryResult = serde_json::from_value(json!({"data": null})).unwrap();
    assert!(result.data.is_empty());

    // A model that only a request contains stays strict. Read as empty, the null would be
    // sent as an empty list, which asks the server to remove every mapping.
    let request = json!({"name": "VAT", "app_mappings": null});
    assert!(serde_json::from_value::<UpsertTaxCodeRequest>(request).is_err());
    let request = json!({"name": "VAT", "app_mappings": []});
    assert!(serde_json::from_value::<UpsertTaxCodeRequest>(request).is_ok());

    let missing = serde_json::from_value::<MeterQueryResult>(json!({})).unwrap_err();
    assert!(
        missing.to_string().contains("missing field `data`"),
        "{missing}"
    );
}

#[test]
fn a_response_only_model_reads_null_as_absent() {
    let mut value: Value = meter("m1");
    value["description"] = Value::Null;
    value["deleted_at"] = Value::Null;
    let meter: Meter = serde_json::from_value(value).unwrap();
    assert_eq!(meter.description, None);
    assert_eq!(meter.deleted_at, None);
}
