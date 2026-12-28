//! Tests against a running OpenMeter that holds no real data.
//!
//! They create and delete meters, customers, plans and notification rules, and
//! they leave behind what the server cannot delete: ingested events, a cancelled
//! subscription, a voided credit grant and notification events. They also update
//! the first billing profile the server lists, which on a new server is the default
//! one, in place with its own content. Point them at a server you can throw away,
//! never at an organization that is in use.
//!
//! They are skipped unless `OPENMETER_TEST_URL` is set:
//!
//! ```text
//! OPENMETER_TEST_URL=http://localhost:8888/api/v3 cargo test --all-features --test integration
//! ```

use std::future::Future;
use std::pin::Pin;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use chrono::{DateTime, Utc};
use openmeter_sdk::models::{
    CreateCreditGrantRequest, CreateCustomerRequest, CreateEntitlementMeteredRequest,
    CreateFeatureRequest, CreateMeterRequest, CreateNotificationChannelRequest, CreatePlanRequest,
    CustomerUsageAttribution, Entitlement, EntitlementGrantCreateRequest, Event,
    FeatureMeterReference, FeatureReference, ListCustomersParams, ListCustomersParamsFilter,
    ListEventsParamsFilter, ListMeteringEventsParams, ListMetersParams, ListMetersParamsFilter,
    ListSubscriptionsParams, ListSubscriptionsParamsFilter, Meter, MeterQueryRequest,
    NotificationChannelReference, NotificationRule, NotificationRuleInvoiceCreatedRequest,
    PlanPhase, Price, PriceFlat, PriceFree, RateCard, RecurringPeriodInput, StringFieldFilter,
    SubscriptionCancel, SubscriptionChangeCustomer, SubscriptionChangePlan, SubscriptionCreate,
    SubscriptionEditTimingEnum, ULIDFieldFilter, UpdateBillingNotificationChannelRequest,
    UpdateFeatureRequest, UpdateMeterRequest, UpsertBillingProfileRequest, UpsertCustomerRequest,
};
use openmeter_sdk::{Client, CursorPageParams, Error, OneOrMany, PageParams, Sort};

/// A name under `.invalid` never resolves, so no webhook can be delivered anywhere.
const WEBHOOK_URL: &str = "https://openmeter-sdk-test.invalid/hook";
const MISSING_ID: &str = "01G65Z755AFWAKHE12NY0CQ9FH";

/// The base URL of the test server, or `None` when the tests are not asked for.
fn test_url() -> Option<String> {
    // Not OPENMETER_URL: a shell that has it set for an application must not
    // make a plain `cargo test` write to that application's organization.
    let url = std::env::var("OPENMETER_TEST_URL")
        .ok()
        .filter(|url| !url.is_empty());
    if url.is_none() {
        eprintln!("skipped: OPENMETER_TEST_URL is not set");
    }
    url
}

fn unique(prefix: &str) -> String {
    // The clock can give two tests that run side by side the same time.
    static CALLS: AtomicUsize = AtomicUsize::new(0);
    let since_epoch = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .expect("the clock is past 1970");
    format!(
        "{prefix}_{}_{:04x}_{}",
        since_epoch.as_nanos(),
        std::process::id() & 0xffff,
        CALLS.fetch_add(1, Ordering::Relaxed)
    )
}

type Step = Pin<Box<dyn Future<Output = Result<(), Error>> + Send>>;

/// The calls that undo what a test created. They run after the test, last one first,
/// so that what depends on a resource goes before the resource.
#[derive(Clone, Default)]
struct Cleanup(Arc<Mutex<Vec<(&'static str, Step)>>>);

impl Cleanup {
    fn defer<T>(
        &self,
        what: &'static str,
        call: impl Future<Output = Result<T, Error>> + Send + 'static,
    ) {
        let step: Step = Box::pin(async move { call.await.map(drop) });
        self.0
            .lock()
            .expect("the cleanup list is not poisoned")
            .push((what, step));
    }
}

/// The `id` of a union value, whichever variant the server answered with.
fn id_of(created: &impl serde::Serialize) -> String {
    serde_json::to_value(created).expect("a model is JSON")["id"]
        .as_str()
        .expect("the model has an id")
        .to_owned()
}

/// Runs `test` against the server, then the cleanup it registered, even when the test fails.
async fn scenario<Fut>(test: impl FnOnce(Client, Cleanup) -> Fut)
where
    Fut: Future<Output = ()> + Send + 'static,
{
    let Some(url) = test_url() else {
        return;
    };
    let client = Client::new(url).expect("OPENMETER_TEST_URL is a usable base URL");
    let cleanup = Cleanup::default();
    let outcome = tokio::spawn(test(client, cleanup.clone())).await;
    let steps = std::mem::take(&mut *cleanup.0.lock().expect("the cleanup list is not poisoned"));
    let mut leftovers = Vec::new();
    for (what, step) in steps.into_iter().rev() {
        if let Err(error) = step.await {
            leftovers.push(format!("{what}: {error}"));
        }
    }
    if let Err(failure) = outcome {
        if !leftovers.is_empty() {
            eprintln!("cleanup failed: {leftovers:?}");
        }
        std::panic::resume_unwind(failure.into_panic());
    }
    assert!(leftovers.is_empty(), "cleanup failed: {leftovers:?}");
}

/// Polls until `check` returns a value: ingested events reach storage asynchronously.
async fn eventually<T, Fut>(mut check: impl FnMut() -> Fut) -> T
where
    Fut: Future<Output = Option<T>>,
{
    for _ in 0..60 {
        if let Some(found) = check().await {
            return found;
        }
        tokio::time::sleep(Duration::from_secs(1)).await;
    }
    panic!("the condition was not met within 60 seconds");
}

async fn new_meter(client: &Client, cleanup: &Cleanup, name: Option<&str>) -> Meter {
    let key = unique("sdk_meter");
    let request = CreateMeterRequest::new(name.unwrap_or(&key), &key, "sum", &key)
        .value_property("$.tokens")
        .dimensions([("model".to_owned(), "$.model".to_owned())]);
    let meter = client
        .meters()
        .create(&request)
        .await
        .expect("the meter is created");
    let meters = client.meters();
    let id = meter.id.clone();
    cleanup.defer("delete meter", async move { meters.delete(&id).await });
    meter
}

fn by_key(key: &str) -> ListMetersParams {
    ListMetersParams::new()
        .filter(ListMetersParamsFilter::new().key(StringFieldFilter::new().eq(key)))
}

#[tokio::test]
async fn meter_lifecycle() {
    scenario(|client, cleanup| async move {
        // The test deletes the meter itself. The cleanup's second delete is answered with 204.
        let meter = new_meter(&client, &cleanup, None).await;
        let meters = client.meters();
        assert_eq!(meters.get(&meter.id).await.unwrap(), meter);
        let found = meters.list(&by_key(&meter.key)).await.unwrap();
        assert_eq!(found.data, std::slice::from_ref(&meter));
        assert_eq!(found.meta.page.total, 1);

        let update = UpdateMeterRequest::new()
            .name("Renamed")
            .description("by the SDK");
        let updated = meters.update(&meter.id, &update).await.unwrap();
        assert_eq!(updated.name, "Renamed");
        assert_eq!(updated.description.as_deref(), Some("by the SDK"));

        meters.delete(&meter.id).await.unwrap();
        assert!(
            meters
                .list(&by_key(&meter.key))
                .await
                .unwrap()
                .data
                .is_empty()
        );
    })
    .await;
}

#[tokio::test]
async fn list_all_walks_real_pages() {
    scenario(|client, cleanup| async move {
        let name = unique("sdk_paging");
        let mut created = Vec::new();
        for _ in 0..3 {
            created.push(new_meter(&client, &cleanup, Some(&name)).await.id);
        }
        let params = ListMetersParams::new()
            .page(PageParams::new().size(2))
            .sort(Sort::asc("created_at"))
            .filter(ListMetersParamsFilter::new().name(StringFieldFilter::new().eq(&name)));
        let listed = client.meters().list_all(&params).into_vec().await.unwrap();
        let ids: Vec<String> = listed.into_iter().map(|meter| meter.id).collect();
        assert_eq!(ids, created);
    })
    .await;
}

#[tokio::test]
async fn a_missing_resource_is_an_api_error() {
    scenario(|client, _| async move {
        let error = client.meters().get(MISSING_ID).await.unwrap_err();
        let api = error
            .as_api()
            .unwrap_or_else(|| panic!("expected an API error, got {error:?}"));
        assert_eq!(api.status().as_u16(), 404);
        assert!(api.title().is_some() && api.instance().is_some(), "{api:?}");
        assert!(error.to_string().starts_with("404 "), "{error}");
    })
    .await;
}

#[tokio::test]
async fn an_invalid_request_reports_the_offending_parameters() {
    scenario(|client, _| async move {
        let params = ListMetersParams::new().sort("no_such_field");
        let error = client.meters().list(&params).await.unwrap_err();
        let api = error
            .as_api()
            .unwrap_or_else(|| panic!("expected an API error, got {error:?}"));
        assert_eq!(api.status().as_u16(), 400);
        assert!(
            api.problem()["invalid_parameters"].is_array(),
            "{:?}",
            api.problem()
        );
    })
    .await;
}

#[tokio::test]
async fn ingested_events_can_be_listed_and_queried() {
    scenario(|client, cleanup| async move {
        let meter = new_meter(&client, &cleanup, None).await;
        let subject = unique("sdk_subject");
        let now = DateTime::from_timestamp(Utc::now().timestamp(), 0).expect("a valid time");
        let event = |tokens: u32| {
            let data = serde_json::json!({"tokens": tokens.to_string(), "model": "gpt"});
            Event::new(
                unique("event"),
                "rust-sdk-test",
                &meter.event_type,
                &subject,
            )
            .time(now)
            .data(data.as_object().cloned())
        };
        let events = client.events();
        events.ingest_event(&event(1)).await.unwrap();
        events.ingest_events(&[event(2), event(3)]).await.unwrap();
        events
            .ingest_events_json(&OneOrMany::One(event(4)))
            .await
            .unwrap();
        events
            .ingest_events_json(&vec![event(5)].into())
            .await
            .unwrap();

        let by_subject =
            ListEventsParamsFilter::new().subject(StringFieldFilter::new().eq(&subject));
        let params = ListMeteringEventsParams::new().filter(by_subject);
        eventually(|| async {
            let stored = events.list(&params).await.unwrap().data.len();
            (stored == 5).then_some(())
        })
        .await;

        let paged = params.clone().page(CursorPageParams::new().size(2));
        let walked = events.list_all(&paged).into_vec().await.unwrap();
        let mut tokens: Vec<String> = walked
            .iter()
            .filter_map(|item| item.event.data.clone().flatten())
            .filter_map(|data| data["tokens"].as_str().map(str::to_owned))
            .collect();
        tokens.sort();
        assert_eq!(tokens, ["1", "2", "3", "4", "5"]);

        let window = MeterQueryRequest::new()
            .from(now - Duration::from_secs(3600))
            .to(now + Duration::from_secs(3600));
        let meters = client.meters();
        let rows = eventually(|| async {
            let rows = meters.query(&meter.id, &window).await.unwrap().data;
            (!rows.is_empty()).then_some(rows)
        })
        .await;
        let total: f64 = rows
            .iter()
            .map(|row| row.value.parse::<f64>().unwrap())
            .sum();
        assert_eq!(total, 15.0);

        let csv = meters.query_csv(&meter.id, &window).await.unwrap();
        assert!(csv.starts_with("from,to,"), "{csv}");
        let mut stream = meters.query_csv_stream(&meter.id, &window).await.unwrap();
        let mut streamed = Vec::new();
        while let Some(chunk) = stream.chunk().await.unwrap() {
            streamed.extend_from_slice(&chunk);
        }
        assert_eq!(String::from_utf8(streamed).unwrap(), csv);
    })
    .await;
}

#[tokio::test]
async fn customer_lifecycle() {
    scenario(|client, cleanup| async move {
        let key = unique("sdk_customer");
        let request = CreateCustomerRequest::new("SDK customer", &key)
            .usage_attribution(CustomerUsageAttribution::new([key.clone()]));
        let customers = client.customers();
        let customer = customers.create(&request).await.unwrap();
        let (service, id) = (customers.clone(), customer.id.clone());
        cleanup.defer("delete customer", async move { service.delete(&id).await });

        assert_eq!(customers.get(&customer.id).await.unwrap().key, key);
        let renamed = customers
            .upsert(&customer.id, &UpsertCustomerRequest::new("Renamed"))
            .await
            .unwrap();
        assert_eq!(renamed.name, "Renamed");
        let filter = ListCustomersParamsFilter::new().key(StringFieldFilter::new().eq(&key));
        let found = customers
            .list_all(&ListCustomersParams::new().filter(filter))
            .into_vec()
            .await
            .unwrap();
        let ids: Vec<&str> = found.iter().map(|customer| customer.id.as_str()).collect();
        assert_eq!(ids, [customer.id.as_str()]);
    })
    .await;
}

#[tokio::test]
async fn a_plan_with_a_union_typed_price_round_trips() {
    scenario(|client, cleanup| async move {
        let key = unique("sdk_plan");
        let rate_card = RateCard::new("Fee", "fee", PriceFlat::new("10"))
            .billing_cadence("P1M")
            .payment_term("in_advance");
        let phases = [PlanPhase::new("Default", "default", [rate_card])];
        let plans = client.plans();
        let plan = plans
            .create(&CreatePlanRequest::new(
                "SDK plan", &key, "USD", "P1M", phases,
            ))
            .await
            .unwrap();
        let (service, id) = (plans.clone(), plan.id.clone());
        cleanup.defer("delete plan", async move { service.delete(&id).await });

        let read = plans.get(&plan.id).await.unwrap();
        let Price::Flat(price) = &read.phases[0].rate_cards[0].price else {
            panic!(
                "expected a flat price, got {:?}",
                read.phases[0].rate_cards[0].price
            );
        };
        assert_eq!(price.amount.parse::<f64>().unwrap(), 10.0);
    })
    .await;
}

#[tokio::test]
async fn plan_subscription_entitlement_and_credit_flow() {
    scenario(|client, cleanup| async move {
        let meter = new_meter(&client, &cleanup, None).await;
        let key = unique("sdk_flow");

        let features = client.features();
        let feature = features
            .create(
                &CreateFeatureRequest::new("Tokens", &key)
                    .meter(FeatureMeterReference::new(&meter.id)),
            )
            .await
            .unwrap();
        let (service, id) = (features.clone(), feature.id.clone());
        cleanup.defer("delete feature", async move { service.delete(&id).await });
        // An explicit null clears the unit cost. The server answers 400 when the field is left out.
        let cleared = features
            .update(&feature.id, &UpdateFeatureRequest::new().unit_cost(None))
            .await
            .unwrap();
        assert_eq!((cleared.id, cleared.unit_cost), (feature.id.clone(), None));

        let customers = client.customers();
        let customer = customers
            .create(
                &CreateCustomerRequest::new("Flow", &key)
                    .currency("USD")
                    .usage_attribution(CustomerUsageAttribution::new([key.clone()])),
            )
            .await
            .unwrap();
        let (service, id) = (customers.clone(), customer.id.clone());
        cleanup.defer("delete customer", async move { service.delete(&id).await });

        // A charge would open an invoice, and the server keeps a customer who has an open invoice.
        let usage = RateCard::new("Usage", &feature.key, PriceFree::new())
            .feature(FeatureReference::new(&feature.id))
            .billing_cadence("P1M");
        let phases = [PlanPhase::new("Default", "default", [usage])];
        let plans = client.plans();
        let plan = plans
            .create(&CreatePlanRequest::new(
                "Flow plan",
                &key,
                "USD",
                "P1M",
                phases,
            ))
            .await
            .unwrap();
        let (service, id) = (plans.clone(), plan.id.clone());
        cleanup.defer("delete plan", async move { service.delete(&id).await });
        plans.publish(&plan.id).await.unwrap();
        let (service, id) = (plans.clone(), plan.id.clone());
        cleanup.defer("archive plan", async move { service.archive(&id).await });

        let subscriptions = client.subscriptions();
        let subscription = subscriptions
            .create(
                &SubscriptionCreate::new(SubscriptionChangeCustomer::new().id(&customer.id))
                    .plan(SubscriptionChangePlan::new().id(&plan.id)),
            )
            .await
            .unwrap();
        let (service, id) = (subscriptions.clone(), subscription.id.clone());
        cleanup.defer("cancel subscription", async move {
            let now = SubscriptionCancel::new().timing(SubscriptionEditTimingEnum::Immediate);
            service.cancel(&id, &now).await
        });
        assert_eq!(
            subscriptions
                .get(&subscription.id)
                .await
                .unwrap()
                .customer_id,
            customer.id
        );
        let by_customer = ListSubscriptionsParamsFilter::new()
            .customer_id(ULIDFieldFilter::new().eq(&customer.id));
        let listed = subscriptions
            .list_all(&ListSubscriptionsParams::new().filter(by_customer))
            .into_vec()
            .await
            .unwrap();
        let ids: Vec<&str> = listed
            .iter()
            .map(|subscription| subscription.id.as_str())
            .collect();
        assert_eq!(ids, [subscription.id.as_str()]);

        let entitlements = client.customers().entitlements();
        let request = CreateEntitlementMeteredRequest::new(
            FeatureReference::new(&feature.id),
            RecurringPeriodInput::new("P1M"),
        );
        let entitlement = entitlements
            .create(&customer.id, &request.into())
            .await
            .unwrap();
        // Registered before the variant is checked, so an unexpected one is deleted as well.
        let (service, customer_id, id) = (
            entitlements.clone(),
            customer.id.clone(),
            id_of(&entitlement),
        );
        cleanup.defer("delete entitlement", async move {
            service.delete(&customer_id, &id).await
        });
        let Entitlement::Metered(entitlement) = entitlement else {
            panic!("expected a metered entitlement, got {entitlement:?}");
        };
        entitlements
            .grants()
            .create(
                &customer.id,
                &entitlement.id,
                &EntitlementGrantCreateRequest::new("100", Utc::now()),
            )
            .await
            .unwrap();
        let access = client
            .entitlements()
            .get_customer_access(&customer.id, &feature.key)
            .await
            .unwrap();
        assert!(access.has_access);

        let grants = client.customers().credits().grants();
        let grant = grants
            .create(
                &customer.id,
                &CreateCreditGrantRequest::new("Top-up", "none", "USD", "50"),
            )
            .await
            .unwrap();
        let (service, customer_id, id) = (grants.clone(), customer.id.clone(), grant.id.clone());
        cleanup.defer("void credit grant", async move {
            service.void(&customer_id, &id, None).await
        });
        let listed = grants
            .list_all(&customer.id, &Default::default())
            .into_vec()
            .await
            .unwrap();
        let ids: Vec<&str> = listed.iter().map(|grant| grant.id.as_str()).collect();
        assert_eq!(ids, [grant.id.as_str()]);
        let transactions = client
            .customers()
            .credits()
            .transactions()
            .list_all(&customer.id, &Default::default())
            .into_vec()
            .await
            .unwrap();
        let amounts: Vec<f64> = transactions
            .iter()
            .map(|item| item.amount.parse().unwrap())
            .collect();
        assert_eq!(amounts, [50.0]);
    })
    .await;
}

#[tokio::test]
async fn a_model_read_from_the_api_can_be_sent_back() {
    scenario(|client, _| async move {
        let billing = client.billing();
        let Some(profile) = billing.list_profiles_all(&Default::default()).next().await else {
            eprintln!("skipped: the server has no billing profile");
            return;
        };
        let profile = profile.unwrap();
        // The supplier carries an id the server fills in and refuses to take back.
        assert!(profile.supplier.id.is_some());
        let mut unchanged = UpsertBillingProfileRequest::new(
            &profile.name,
            profile.supplier.clone(),
            profile.workflow.clone(),
            profile.default,
        );
        unchanged.description = profile.description.clone();
        unchanged.labels = profile.labels.clone();
        let updated = billing
            .update_profile(&profile.id, &unchanged)
            .await
            .unwrap();
        assert_eq!(updated.supplier, profile.supplier);
        assert_eq!(updated.workflow, profile.workflow);
    })
    .await;
}

#[tokio::test]
async fn notification_channel_and_rule_lifecycle() {
    scenario(|client, cleanup| async move {
        let name = unique("sdk_channel");
        let notifications = client.notifications();
        let channel = notifications
            .create_billing_channel(&CreateNotificationChannelRequest::new(
                &name,
                "webhook",
                WEBHOOK_URL,
            ))
            .await
            .unwrap();
        let (service, id) = (notifications.clone(), channel.id.clone());
        cleanup.defer("delete channel", async move {
            service.delete_billing_channel(&id).await
        });

        let renamed = format!("{name}_2");
        let update = UpdateBillingNotificationChannelRequest::new(&renamed, "webhook", WEBHOOK_URL);
        notifications
            .update_billing_channel(&channel.id, &update)
            .await
            .unwrap();
        assert_eq!(
            notifications
                .get_billing_channel(&channel.id)
                .await
                .unwrap()
                .name,
            renamed
        );

        // The rule matches every new invoice. Nothing can be delivered to the channel's URL.
        let request = NotificationRuleInvoiceCreatedRequest::new(
            &name,
            [NotificationChannelReference::new(&channel.id)],
        );
        let internal = client.internal().notifications();
        let rule = internal.create_billing_rule(&request.into()).await.unwrap();
        let (service, id) = (internal.clone(), id_of(&rule));
        cleanup.defer("delete rule", async move {
            service.delete_billing_rule(&id).await
        });
        let NotificationRule::InvoiceCreated(rule) = rule else {
            panic!("expected an invoice rule, got {rule:?}");
        };

        let read = internal.get_billing_rule(&rule.id).await.unwrap();
        assert!(
            matches!(read, NotificationRule::InvoiceCreated(_)),
            "{read:?}"
        );
        let event = internal.test_billing_rule(&rule.id).await.unwrap();
        internal.get_billing_event(&event.id).await.unwrap();
    })
    .await;
}

#[tokio::test]
async fn every_list_response_envelope_decodes() {
    scenario(|client, _| async move {
        let mut failures = Vec::new();
        macro_rules! check {
            ($($call:expr),+ $(,)?) => {
                $(if let Err(error) = $call.await {
                    failures.push(format!("{}: {error}", stringify!($call)));
                })+
            };
        }
        check!(
            client.addons().list(&Default::default()),
            client.apps().list(&Default::default()),
            client.apps().list_catalog(&Default::default()),
            client.billing().list_profiles(&Default::default()),
            client.charges().list(&Default::default()),
            client.currencies().list(&Default::default()),
            client.customers().list(&Default::default()),
            client.entitlements().list(&Default::default()),
            client.events().list(&Default::default()),
            client.features().list(&Default::default()),
            client.grants().list(&Default::default()),
            client.invoices().list(&Default::default()),
            client.llm_cost().list_prices(&Default::default()),
            client.llm_cost().list_overrides(&Default::default()),
            client.meters().list(&Default::default()),
            client
                .notifications()
                .list_billing_channels(&Default::default()),
            client
                .internal()
                .notifications()
                .list_billing_rules(&Default::default()),
            client
                .internal()
                .notifications()
                .list_billing_events(&Default::default()),
            client
                .internal()
                .notifications()
                .list_billing_event_types(&Default::default()),
            client.plans().list(&Default::default()),
            client.subscriptions().list(&Default::default()),
            client.tax().list_codes(&Default::default()),
            client.defaults().get_organization_tax_codes(),
        );
        assert!(failures.is_empty(), "{}", failures.join("\n"));
    })
    .await;
}

#[cfg(feature = "blocking")]
#[test]
fn the_blocking_client_works_against_the_server() {
    let Some(url) = test_url() else {
        return;
    };
    let client =
        openmeter_sdk::blocking::Client::new(url).expect("OPENMETER_TEST_URL is a usable base URL");
    let key = unique("sdk_blocking_meter");
    let meter = client
        .meters()
        .create(&CreateMeterRequest::new(&key, &key, "count", &key))
        .unwrap();
    let outcome = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
        assert_eq!(client.meters().get(&meter.id).unwrap().key, key);
        let listed: Vec<String> = client
            .meters()
            .list_all(&by_key(&key))
            .map(|meter| meter.map(|meter| meter.id))
            .collect::<Result<_, _>>()
            .unwrap();
        assert_eq!(listed, std::slice::from_ref(&meter.id));
        let error = client.meters().get(MISSING_ID).unwrap_err();
        assert_eq!(error.status().map(|status| status.as_u16()), Some(404));
    }));
    client.meters().delete(&meter.id).unwrap();
    if let Err(failure) = outcome {
        std::panic::resume_unwind(failure);
    }
}
