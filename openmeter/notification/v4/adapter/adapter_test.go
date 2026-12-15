package adapter_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	eventdb "github.com/openmeterio/openmeter/openmeter/ent/db/notificationevent"
	"github.com/openmeterio/openmeter/openmeter/ent/db/notificationrule"
	"github.com/openmeterio/openmeter/openmeter/notification"
	legacyadapter "github.com/openmeterio/openmeter/openmeter/notification/adapter"
	"github.com/openmeterio/openmeter/openmeter/notification/internal/eventpayload"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	notificationadapter "github.com/openmeterio/openmeter/openmeter/notification/v4/adapter"
	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
)

func TestAdapter(t *testing.T) {
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEntMigrated)
	client := testDB.EntDriver.Client()
	t.Cleanup(func() {
		require.NoError(t, client.Close())

		testDB.Close(t)
	})

	recorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { require.NoError(t, tracerProvider.Shutdown(context.WithoutCancel(t.Context()))) })

	adapter, err := notificationadapter.New(notificationadapter.Config{
		Client: client,
		Logger: testutils.NewDiscardLogger(t),
		Tracer: tracerProvider.Tracer("notification-adapter-test"),
	})
	require.NoError(t, err)

	t.Run("ChannelEventTypeFiltering", func(t *testing.T) {
		// Given Channels with overlapping, empty and NULL subscriptions, queries select exact memberships before paging.
		namespace := ulid.Make().String()
		var ids []string
		for idx, subscriptions := range []v4.EventTypeFilter{
			{"v1.invoice.created"},
			{"v1.invoice.created", "v1.invoice.updated"},
			{"v2.invoice.created"},
			{},
			nil,
		} {
			channel, err := adapter.CreateChannel(t.Context(), v4.CreateChannelAdapterInput{
				CreateChannelInput: v4.CreateChannelInput{
					Namespace:       namespace,
					ChannelType:     v4.ChannelTypeWebhook,
					Name:            fmt.Sprintf("filter-%d", idx),
					EventTypeFilter: subscriptions,
					Config:          v4.WebhookConfig{URL: "https://example.com"},
				},

				Generation:      1,
				ReconcileStatus: v4.ChannelReconcileStatusUnknown,
				ReconcileNextAt: time.Now().UTC(),
			})
			require.NoError(t, err)

			ids = append(ids, channel.ManagedFields().ID)
		}

		require.NoError(t, client.NotificationChannel.UpdateOneID(ids[4]).ClearEventTypeFilter().Exec(t.Context()))

		type test struct {
			name   string
			filter *filter.FilterString
			want   []string
		}

		cases := []test{
			{
				name: "Omitted",
				want: ids,
			},
			{
				name:   "Empty",
				filter: &filter.FilterString{},
				want:   ids,
			},
			{
				name:   "Equal",
				filter: &filter.FilterString{Eq: new("v1.invoice.created")},
				want:   ids[:2],
			},
			{
				name:   "DifferentVersion",
				filter: &filter.FilterString{Eq: new("v2.invoice.created")},
				want:   ids[2:3],
			},
			{
				name:   "NotEqualIncludesEmpty",
				filter: &filter.FilterString{Ne: new("v1.invoice.created")},
				want:   ids[2:],
			},
			{
				name:   "In",
				filter: &filter.FilterString{In: new([]string{"v1.invoice.updated", "v2.invoice.created"})},
				want:   ids[1:3],
			},
			{
				name:   "NotIn",
				filter: &filter.FilterString{Nin: new([]string{"v1.invoice.created", "v2.invoice.created"})},
				want:   ids[3:],
			},
			{
				name:   "EmptyIn",
				filter: &filter.FilterString{In: new([]string{})},
			},
			{
				name:   "EmptyNotIn",
				filter: &filter.FilterString{Nin: new([]string{})},
				want:   ids,
			},
			{
				name: "OrSkipsEmptyChild",
				filter: &filter.FilterString{
					Or: new([]filter.FilterString{
						{},
						{Eq: new("v1.invoice.created")},
					}),
				},
				want: ids[:2],
			},
			{
				name: "NestedOrSkipsEmptyChild",
				filter: &filter.FilterString{
					And: new([]filter.FilterString{
						{Eq: new("v1.invoice.created")},
						{Or: new([]filter.FilterString{
							{Eq: new("v1.invoice.updated")},
							{},
						})},
					}),
				},
				want: ids[1:2],
			},
			{
				name: "Nested",
				filter: &filter.FilterString{
					And: new([]filter.FilterString{
						{Eq: new("v1.invoice.created")},
						{Or: new([]filter.FilterString{
							{Eq: new("v1.invoice.updated")},
							{Eq: new("v2.invoice.created")},
						})},
					}),
				},
				want: ids[1:2],
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				// When querying one result per page, then only matching subscriptions appear across every page.
				input := v4.ListChannelsInput{
					ListInput: v4.ListInput{
						Namespace: namespace,
						Limit:     new(1),
					},

					ChannelType: &filter.FilterString{Eq: new("webhook")},
					EventType:   tc.filter,
				}

				var actual []string
				for range len(ids) + 1 {
					page, err := adapter.ListChannels(t.Context(), input)
					require.NoError(t, err)

					for _, item := range page.Items {
						actual = append(actual, item.ManagedFields().ID)
					}

					if page.NextCursor == nil {
						break
					}

					input.Cursor = page.NextCursor
				}

				require.ElementsMatch(t, tc.want, actual)
			})
		}

		t.Run("UnrelatedConfigIsNotDecoded", func(t *testing.T) {
			// Given malformed configuration on an unrelated subscription, filtering must exclude it before mapping.
			require.NoError(t, client.NotificationChannel.UpdateOneID(ids[2]).SetConfig(json.RawMessage(`[1]`)).Exec(t.Context()))

			page, err := adapter.ListChannels(t.Context(), v4.ListChannelsInput{
				ListInput: v4.ListInput{
					Namespace: namespace,
				},

				EventType: &filter.FilterString{Eq: new("v1.invoice.created")},
			})
			require.NoError(t, err)
			require.Len(t, page.Items, 2)
		})
	})

	t.Run("LockedReads", func(t *testing.T) {
		// Given persisted resources, locked reads protect them from writers that do not use advisory locks.
		namespace := ulid.Make().String()
		channel, err := adapter.CreateChannel(t.Context(), v4.CreateChannelAdapterInput{
			CreateChannelInput: v4.CreateChannelInput{
				Namespace:   namespace,
				ChannelType: v4.ChannelTypeWebhook,
				Name:        "locked reads",
				Config:      v4.WebhookConfig{URL: "https://example.com"},
			},

			Generation:      1,
			ReconcileStatus: v4.ChannelReconcileStatusUnknown,
			ReconcileNextAt: time.Now().UTC(),
		})
		require.NoError(t, err)

		channelID := channel.(*v4.WebhookChannel).NamespacedID
		rule, err := adapter.CreateRule(t.Context(), v4.CreateRuleInput{
			Namespace: namespace,
			Name:      "locked reads",
			EventType: v4.EventType{
				Name:    "test.created",
				Version: 1,
			},
			Config: json.RawMessage(`{}`),
		})
		require.NoError(t, err)

		event, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.Event, error) {
			event, err := adapter.CreateEvent(ctx, v4.CreateEventInput{
				Namespace: namespace,
				EventType: rule.EventType,
				Payload:   json.RawMessage(`{}`),
			})
			if err != nil {
				return nil, err
			}

			err = adapter.CreateEventDeliveryStatuses(ctx, v4.CreateEventDeliveryStatusInput{
				DispatchQueuedAt:   time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC),
				Namespace:          namespace,
				EventID:            event.ID,
				ChannelID:          channelID.ID,
				State:              v4.EventDeliveryStatusStateSuccess,
				DispatchGeneration: 1,
			})

			return event, err
		})
		require.NoError(t, err)

		status, err := adapter.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{
			Namespace: namespace,
			EventID:   event.ID,
			ChannelID: channelID.ID,
		})
		require.NoError(t, err)

		secondNamespace := ulid.Make().String()

		secondChannel, err := adapter.CreateChannel(t.Context(), v4.CreateChannelAdapterInput{
			CreateChannelInput: v4.CreateChannelInput{
				Namespace:   secondNamespace,
				ChannelType: v4.ChannelTypeWebhook,
				Name:        "second locked channel",
				Config:      v4.WebhookConfig{URL: "https://example.com"},
			},

			Generation:      1,
			ReconcileStatus: v4.ChannelReconcileStatusUnknown,
			ReconcileNextAt: time.Now().UTC(),
		})
		require.NoError(t, err)

		secondRule, err := adapter.CreateRule(t.Context(), v4.CreateRuleInput{
			Namespace: secondNamespace,
			Name:      "second locked rule",
			EventType: rule.EventType,
			Config:    json.RawMessage(`{}`),
		})
		require.NoError(t, err)

		secondEvent, err := adapter.CreateEvent(t.Context(), v4.CreateEventInput{
			Namespace: secondNamespace,
			EventType: rule.EventType,
			Payload:   json.RawMessage(`{}`),
		})
		require.NoError(t, err)

		err = adapter.CreateEventDeliveryStatuses(t.Context(), v4.CreateEventDeliveryStatusInput{
			DispatchQueuedAt:   time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC),
			Namespace:          secondNamespace,
			EventID:            secondEvent.ID,
			ChannelID:          secondChannel.ManagedFields().ID,
			State:              v4.EventDeliveryStatusStatePending,
			DispatchGeneration: 1,
		})
		require.NoError(t, err)

		secondStatus, err := adapter.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{
			Namespace: secondNamespace,
			EventID:   secondEvent.ID,
			ChannelID: secondChannel.ManagedFields().ID,
		})
		require.NoError(t, err)

		type test struct {
			name    string
			ids     []string
			batch   func(context.Context, v4.GetResourcesForUpdateInput) ([]string, error)
			acquire func(context.Context, string, v4.LockBehavior) (bool, error)
			read    func(context.Context) error
			mutate  func(context.Context) error
		}

		cases := []test{
			{
				name: "Channel",
				ids:  []string{channelID.ID, secondChannel.ManagedFields().ID},
				batch: func(ctx context.Context, input v4.GetResourcesForUpdateInput) ([]string, error) {
					resources, err := adapter.GetChannelsForUpdate(ctx, input)
					if err != nil {
						return nil, err
					}

					ids := make([]string, 0, len(resources))
					for _, resource := range resources {
						ids = append(ids, resource.ManagedFields().ID)
					}

					return ids, nil
				},

				acquire: func(ctx context.Context, namespace string, behavior v4.LockBehavior) (bool, error) {
					resource, err := adapter.GetChannelForUpdate(ctx, v4.GetChannelForUpdateInput{
						LockBehavior: behavior,
						GetChannelInput: v4.GetChannelInput{
							NamespacedID: models.NamespacedID{
								Namespace: namespace,
								ID:        channelID.ID,
							},
						},
					})

					return resource != nil, err
				},
				read: func(ctx context.Context) error {
					_, err := adapter.GetChannel(ctx, v4.GetChannelInput{
						NamespacedID: channelID,
					})

					return err
				},
				mutate: func(ctx context.Context) error {
					return client.NotificationChannel.UpdateOneID(channelID.ID).SetName("updated").Exec(ctx)
				},
			},
			{
				name: "Rule",
				ids:  []string{rule.ID, secondRule.ID},
				batch: func(ctx context.Context, input v4.GetResourcesForUpdateInput) ([]string, error) {
					resources, err := adapter.GetRulesForUpdate(ctx, input)
					if err != nil {
						return nil, err
					}

					ids := make([]string, 0, len(resources))
					for _, resource := range resources {
						ids = append(ids, resource.ID)
					}

					return ids, nil
				},

				acquire: func(ctx context.Context, namespace string, behavior v4.LockBehavior) (bool, error) {
					resource, err := adapter.GetRuleForUpdate(ctx, v4.GetRuleForUpdateInput{
						LockBehavior: behavior,
						GetRuleInput: v4.GetRuleInput{
							NamespacedID: models.NamespacedID{
								Namespace: namespace,
								ID:        rule.ID,
							},
						},
					})

					return resource != nil, err
				},
				read: func(ctx context.Context) error {
					_, err := adapter.GetRule(ctx, v4.GetRuleInput{
						NamespacedID: rule.NamespacedID,
					})

					return err
				},
				mutate: func(ctx context.Context) error {
					return client.NotificationRule.UpdateOneID(rule.ID).SetName("updated").Exec(ctx)
				},
			},
			{
				name: "Event",
				ids:  []string{event.ID, secondEvent.ID},
				batch: func(ctx context.Context, input v4.GetResourcesForUpdateInput) ([]string, error) {
					resources, err := adapter.GetEventsForUpdate(ctx, input)
					if err != nil {
						return nil, err
					}

					ids := make([]string, 0, len(resources))
					for _, resource := range resources {
						ids = append(ids, resource.ID)
					}

					return ids, nil
				},

				acquire: func(ctx context.Context, namespace string, behavior v4.LockBehavior) (bool, error) {
					resource, err := adapter.GetEventForUpdate(ctx, v4.GetEventForUpdateInput{
						LockBehavior: behavior,
						GetEventInput: v4.GetEventInput{
							NamespacedID: models.NamespacedID{
								Namespace: namespace,
								ID:        event.ID,
							},
						},
					})

					return resource != nil, err
				},
				read: func(ctx context.Context) error {
					_, err := adapter.GetEvent(ctx, v4.GetEventInput{
						NamespacedID: event.NamespacedID,
					})

					return err
				},
				mutate: func(ctx context.Context) error {
					return client.NotificationEvent.UpdateOneID(event.ID).SetProviderData(v4.ProviderDataCollection{"test": {"id": "updated"}}).Exec(ctx)
				},
			},
			{
				name: "DeliveryStatus",
				ids:  []string{status.ID, secondStatus.ID},
				batch: func(ctx context.Context, input v4.GetResourcesForUpdateInput) ([]string, error) {
					resources, err := adapter.GetEventDeliveryStatusesForUpdate(ctx, input)
					if err != nil {
						return nil, err
					}

					ids := make([]string, 0, len(resources))
					for _, resource := range resources {
						ids = append(ids, resource.ID)
					}

					return ids, nil
				},

				acquire: func(ctx context.Context, namespace string, behavior v4.LockBehavior) (bool, error) {
					resource, err := adapter.GetEventDeliveryStatusForUpdate(ctx, v4.GetEventDeliveryStatusForUpdateInput{
						LockBehavior: behavior,
						GetEventDeliveryStatusInput: v4.GetEventDeliveryStatusInput{
							Namespace: namespace,
							EventID:   event.ID,
							ChannelID: channelID.ID,
						},
					})

					return resource != nil, err
				},
				read: func(ctx context.Context) error {
					_, err := adapter.GetEventDeliveryStatus(ctx, v4.GetEventDeliveryStatusInput{
						Namespace: namespace,
						EventID:   event.ID,
						ChannelID: channelID.ID,
					})

					return err
				},
				mutate: func(ctx context.Context) error {
					return client.NotificationEventDeliveryStatus.UpdateOneID(status.ID).SetReason("updated").Exec(ctx)
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				lock := func(ctx context.Context, namespace string) error {
					_, err := tc.acquire(ctx, namespace, v4.LockBehaviorWait)

					return err
				}

				t.Run("BatchLocking", func(t *testing.T) {
					// Given two rows, request them in reverse order together with a missing ID.
					expected := slices.Clone(tc.ids)
					slices.Sort(expected)
					requested := []models.NamespacedID{
						{
							Namespace: secondNamespace,
							ID:        tc.ids[1],
						},
						{
							Namespace: namespace,
							ID:        "missing",
						},
						{
							Namespace: namespace,
							ID:        tc.ids[0],
						},
					}

					input := v4.GetResourcesForUpdateInput{
						IDs: requested,
					}

					_, err := tc.batch(t.Context(), input)
					require.ErrorAs(t, err, new(*transaction.DriverNotFoundError))

					err = transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
						ids, err := tc.batch(ctx, input)
						require.NoError(t, err)
						require.Equal(t, expected, ids)

						// Both rows remain locked until this transaction ends.
						competing, cancel := context.WithTimeout(t.Context(), time.Second)
						defer cancel()

						skipInput := input
						skipInput.LockBehavior = v4.LockBehaviorSkipLocked

						return transaction.RunWithNoValue(competing, adapter, func(ctx context.Context) error {
							ids, err := tc.batch(ctx, skipInput)
							require.Empty(t, ids)

							return err
						})
					})
					require.NoError(t, err)

					type test struct {
						name     string
						behavior v4.LockBehavior
					}

					cases := []test{
						{
							name:     "Wait",
							behavior: v4.LockBehaviorWait,
						},
						{
							name:     "NoWait",
							behavior: v4.LockBehaviorNoWait,
						},
						{
							name:     "SkipLocked",
							behavior: v4.LockBehaviorSkipLocked,
						},
					}

					for _, behavior := range cases {
						t.Run(behavior.name, func(t *testing.T) {
							// When one of the requested rows is locked by another transaction.
							err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
								if err := lock(ctx, namespace); err != nil {
									return err
								}

								competing, cancel := context.WithTimeout(t.Context(), time.Second)
								defer cancel()

								batchInput := input
								batchInput.LockBehavior = behavior.behavior
								var ids []string
								err := transaction.RunWithNoValue(competing, adapter, func(ctx context.Context) error {
									var err error
									ids, err = tc.batch(ctx, batchInput)

									return err
								})

								// Then skip returns just the unlocked row; other modes preserve their contention behavior.
								switch behavior.behavior {
								case v4.LockBehaviorWait:
									require.Error(t, err)
									require.ErrorIs(t, competing.Err(), context.DeadlineExceeded)
								case v4.LockBehaviorNoWait:
									var sqlErr interface{ SQLState() string }
									require.ErrorAs(t, err, &sqlErr)
									require.Equal(t, "55P03", sqlErr.SQLState())
									require.NoError(t, competing.Err())
								case v4.LockBehaviorSkipLocked:
									require.NoError(t, err)
									require.Equal(t, []string{tc.ids[1]}, ids)
								}

								return nil
							})
							require.NoError(t, err)
						})
					}

					// Swapping namespaces must not match either row through independent IN predicates.
					input.IDs = []models.NamespacedID{
						{
							Namespace: secondNamespace,
							ID:        tc.ids[0],
						},
						{
							Namespace: namespace,
							ID:        tc.ids[1],
						},
					}
					err = transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
						ids, err := tc.batch(ctx, input)
						require.Empty(t, ids)

						return err
					})
					require.NoError(t, err)
				})

				t.Run("RequiresTransaction", func(t *testing.T) {
					// When no transaction owns the read, reject it instead of immediately releasing its lock.
					err := lock(t.Context(), namespace)
					require.ErrorAs(t, err, new(*transaction.DriverNotFoundError))
				})

				t.Run("NamespaceIsolation", func(t *testing.T) {
					// When the ID belongs to another namespace, no row is returned or locked.
					err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
						return lock(ctx, ulid.Make().String())
					})
					require.ErrorAs(t, err, new(*models.GenericNotFoundError))
				})

				t.Run("LockBehavior", func(t *testing.T) {
					type test struct {
						name     string
						behavior v4.LockBehavior
					}

					cases := []test{
						{
							name:     "Wait",
							behavior: v4.LockBehaviorWait,
						},
						{
							name:     "NoWait",
							behavior: v4.LockBehaviorNoWait,
						},
						{
							name:     "SkipLocked",
							behavior: v4.LockBehaviorSkipLocked,
						},
					}

					for _, behavior := range cases {
						t.Run(behavior.name, func(t *testing.T) {
							// Given another transaction owns the row, each behavior handles contention explicitly.
							err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
								if err := lock(ctx, namespace); err != nil {
									return err
								}

								competing, cancel := context.WithTimeout(t.Context(), time.Second)
								defer cancel()

								// When an independent transaction tries to acquire that row.
								err := transaction.RunWithNoValue(competing, adapter, func(ctx context.Context) error {
									acquired, err := tc.acquire(ctx, namespace, behavior.behavior)
									require.False(t, acquired)

									return err
								})

								// Then waiting times out, nowait preserves SQLSTATE, and skip returns no resource.
								switch behavior.behavior {
								case v4.LockBehaviorWait:
									require.Error(t, err)
									require.ErrorIs(t, competing.Err(), context.DeadlineExceeded)
								case v4.LockBehaviorNoWait:
									require.Error(t, err)

									var sqlErr interface{ SQLState() string }
									require.ErrorAs(t, err, &sqlErr)
									require.Equal(t, "55P03", sqlErr.SQLState())
									require.NoError(t, competing.Err())
								case v4.LockBehaviorSkipLocked:
									require.NoError(t, err)
									require.NoError(t, competing.Err())
								}

								return nil
							})
							require.NoError(t, err)

							// Once released, all modes must acquire and return the row.
							err = transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
								acquired, err := tc.acquire(ctx, namespace, behavior.behavior)
								require.True(t, acquired)

								return err
							})
							require.NoError(t, err)
						})
					}
				})

				t.Run("SkippedMissingRow", func(t *testing.T) {
					err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
						acquired, err := tc.acquire(ctx, ulid.Make().String(), v4.LockBehaviorSkipLocked)
						require.False(t, acquired)

						return err
					})
					require.NoError(t, err)
				})

				t.Run("InvalidLockBehavior", func(t *testing.T) {
					acquired, err := tc.acquire(t.Context(), namespace, v4.LockBehavior(-1))
					require.False(t, acquired)
					require.ErrorAs(t, err, new(*models.GenericValidationError))
				})

				type test struct {
					name string
					err  error
				}

				cases := []test{
					{
						name: "Commit",
					},
					{
						name: "Rollback",
						err:  errors.New("abort locked read"),
					},
				}

				for _, outcome := range cases {
					t.Run(outcome.name, func(t *testing.T) {
						// When a nested read acquires the lock, it remains owned by the outer transaction.
						err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
							if err := transaction.RunWithNoValue(ctx, adapter, func(ctx context.Context) error {
								return lock(ctx, namespace)
							}); err != nil {
								return err
							}

							competing, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
							defer cancel()

							// Then ordinary reads succeed, but a direct database writer must wait.
							require.NoError(t, tc.read(competing))

							require.Error(t, tc.mutate(competing))
							require.ErrorIs(t, competing.Err(), context.DeadlineExceeded)

							return outcome.err
						})
						require.ErrorIs(t, err, outcome.err)

						// Both commit and rollback release the lock for subsequent writers.
						ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
						defer cancel()

						require.NoError(t, tc.mutate(ctx))
					})
				}
			})
		}
	})

	t.Run("DeletedResourcesIgnoreUpdates", func(t *testing.T) {
		// Given a resource read before a legacy writer deletes it, the locked update must preserve it.
		type test struct {
			name string
		}

		cases := []test{
			{
				name: "channel",
			},
			{
				name: "rule",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				namespace := ulid.Make().String()
				switch tc.name {
				case "channel":
					created, err := adapter.CreateChannel(t.Context(), v4.CreateChannelAdapterInput{
						CreateChannelInput: v4.CreateChannelInput{
							Namespace:   namespace,
							ChannelType: v4.ChannelTypeWebhook,
							Name:        "original",
							Config:      v4.WebhookConfig{URL: "https://example.com"},
						},

						Generation:      1,
						ReconcileStatus: v4.ChannelReconcileStatusUnknown,
						ReconcileNextAt: time.Now().UTC(),
					})
					require.NoError(t, err)

					id := created.(*v4.WebhookChannel).NamespacedID
					require.NoError(t, client.NotificationChannel.UpdateOneID(id.ID).SetDeletedAt(time.Now().UTC()).Exec(t.Context()))

					deleted, err := adapter.GetChannel(t.Context(), v4.GetChannelInput{
						NamespacedID: id,
					})
					require.NoError(t, err)

					updated, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (v4.ManagedChannel, error) {
						return adapter.UpdateChannel(ctx, v4.UpdateChannelAdapterInput{
							UpdateChannelInput: v4.UpdateChannelInput{
								NamespacedID: id,
								Name:         new("should not persist"),
							},
						})
					})
					require.NoError(t, err)
					require.Equal(t, deleted, updated)

					stored, err := adapter.GetChannel(t.Context(), v4.GetChannelInput{
						NamespacedID: id,
					})
					require.NoError(t, err)
					require.Equal(t, deleted, stored)
				case "rule":
					created, err := adapter.CreateRule(t.Context(), v4.CreateRuleInput{
						Namespace: namespace,
						Name:      "original",
						EventType: v4.EventType{
							Name:    "test.created",
							Version: 1,
						},
						Config: json.RawMessage(`{}`),
					})
					require.NoError(t, err)

					require.NoError(t, client.NotificationRule.UpdateOneID(created.ID).SetDeletedAt(time.Now().UTC()).Exec(t.Context()))

					deleted, err := adapter.GetRule(t.Context(), v4.GetRuleInput{
						NamespacedID: created.NamespacedID,
					})
					require.NoError(t, err)

					updated, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.Rule, error) {
						return adapter.UpdateRule(ctx, v4.UpdateRuleInput{
							NamespacedID: created.NamespacedID,
							Name:         new("should not persist"),
						})
					})
					require.NoError(t, err)
					require.Equal(t, deleted, updated)

					stored, err := adapter.GetRule(t.Context(), v4.GetRuleInput{
						NamespacedID: created.NamespacedID,
					})
					require.NoError(t, err)
					require.Equal(t, deleted, stored)
				}
			})
		}
	})

	t.Run("SharedResources", func(t *testing.T) {
		// Given legacy resources and V4 resources in the same namespace.
		legacy, err := legacyadapter.New(legacyadapter.Config{
			Client: client,
			Logger: testutils.NewDiscardLogger(t),
		})
		require.NoError(t, err)

		namespace := ulid.Make().String()
		legacyChannel, err := legacy.CreateChannel(t.Context(), notification.CreateChannelInput{
			NamespacedModel: models.NamespacedModel{Namespace: namespace},
			Name:            "legacy",
			Type:            notification.ChannelTypeWebhook,
			Config: notification.ChannelConfig{
				ChannelConfigMeta: notification.ChannelConfigMeta{Type: notification.ChannelTypeWebhook},
				WebHook: notification.WebHookChannelConfig{
					URL:           "https://example.com/legacy",
					CustomHeaders: map[string]string{"X-Test": "legacy"},
					SigningSecret: "whsec_" + base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 32))),
				},
			},
		})
		require.NoError(t, err)

		legacyRule, err := legacy.CreateRule(t.Context(), notification.CreateRuleInput{
			NamespacedModel: models.NamespacedModel{Namespace: namespace},
			Name:            "legacy",
			Type:            notification.EventTypeBalanceThreshold,
			Channels:        []string{legacyChannel.ID},
			Config: notification.RuleConfig{
				RuleConfigMeta: notification.RuleConfigMeta{Type: notification.EventTypeBalanceThreshold},
				BalanceThreshold: &notification.BalanceThresholdRuleConfig{
					Thresholds: []notification.BalanceThreshold{
						{
							Type:  notification.BalanceThresholdTypeUsagePercentage,
							Value: 50,
						},
					},
				},
			},
		})
		require.NoError(t, err)

		legacyEvent, err := legacy.CreateEvent(t.Context(), notification.CreateEventInput{
			NamespacedModel: models.NamespacedModel{Namespace: namespace},
			Type:            legacyRule.Type,
			RuleID:          legacyRule.ID,
			Payload: notification.EventPayload{
				EventPayloadMeta: notification.EventPayloadMeta{
					Type:    legacyRule.Type,
					Version: notification.EventPayloadVersionCurrent,
				},
				BalanceThreshold: &notification.BalanceThresholdPayload{},
			},
		})
		require.NoError(t, err)

		channel, err := adapter.CreateChannel(t.Context(), v4.CreateChannelAdapterInput{
			CreateChannelInput: v4.CreateChannelInput{
				Namespace:   namespace,
				Name:        "current",
				ChannelType: v4.ChannelTypeWebhook,
				Config:      v4.WebhookConfig{URL: "https://example.com/current"},
			},

			Generation:      1,
			ReconcileStatus: v4.ChannelReconcileStatusUnknown,
			ReconcileNextAt: time.Now().UTC(),
		})
		require.NoError(t, err)

		currentChannel := channel.(*v4.WebhookChannel)
		event, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.Event, error) {
			return adapter.CreateEvent(ctx, v4.CreateEventInput{
				Namespace: namespace,
				EventType: v4.EventType{
					Name:    "custom.created",
					Version: 1,
				},
				Payload: json.RawMessage(`{}`),
			})
		})
		require.NoError(t, err)

		// When either adapter lists Channels, then both writers share the same rows.
		legacyChannels, err := legacy.ListChannels(t.Context(), notification.ListChannelsInput{
			Namespaces: []string{namespace},
		})
		require.NoError(t, err)
		require.Len(t, legacyChannels.Items, 2)
		require.ElementsMatch(t, []string{legacyChannel.ID, currentChannel.ID}, []string{legacyChannels.Items[0].ID, legacyChannels.Items[1].ID})

		channels, err := adapter.ListChannels(t.Context(), v4.ListChannelsInput{
			ListInput: v4.ListInput{
				Namespace: namespace,
			},
		})
		require.NoError(t, err)
		require.Len(t, channels.Items, 2)
		require.ElementsMatch(t, []string{legacyChannel.ID, currentChannel.ID}, []string{channels.Items[0].(*v4.WebhookChannel).ID, channels.Items[1].(*v4.WebhookChannel).ID})

		legacyEvents, err := legacy.ListEvents(t.Context(), notification.ListEventsInput{
			Namespaces: []string{namespace},
			ID:         &filter.FilterULID{Eq: new(legacyEvent.ID)},
		})
		require.NoError(t, err)
		require.Len(t, legacyEvents.Items, 1)
		require.Equal(t, legacyEvent.ID, legacyEvents.Items[0].ID)

		events, err := adapter.ListEvents(t.Context(), v4.ListEventsInput{
			ListInput: v4.ListInput{
				Namespace: namespace,
			},
		})
		require.NoError(t, err)
		require.Len(t, events.Items, 2)
		require.ElementsMatch(t, []string{event.ID, legacyEvent.ID}, []string{events.Items[0].ID, events.Items[1].ID})

		// Then both adapters read each other's Channels.
		sharedLegacy, err := adapter.GetChannel(t.Context(), v4.GetChannelInput{
			NamespacedID: legacyChannel.NamespacedID,
		})
		require.NoError(t, err)
		require.Equal(t, v4.WebhookConfig(legacyChannel.Config.WebHook), sharedLegacy.(*v4.WebhookChannel).Config)

		sharedCurrent, err := legacy.GetChannel(t.Context(), notification.GetChannelInput(currentChannel.NamespacedID))
		require.NoError(t, err)
		require.Equal(t, currentChannel.Config.URL, sharedCurrent.Config.WebHook.URL)

		t.Run("UpdateSharedChannel", func(t *testing.T) {
			// Given a V1-created Channel with reconciliation state and Rule assignments.
			nextAt := time.Now().UTC().Truncate(time.Microsecond)
			_, err := client.NotificationChannel.UpdateOneID(legacyChannel.ID).
				SetGeneration(7).
				SetReconcileStatus(notification.ChannelReconcileStatusInSync).
				SetReconcileNextAt(nextAt).
				Save(t.Context())
			require.NoError(t, err)

			// When V4 updates desired state, then V1 sees the same config and identity.
			_, err = transaction.Run(t.Context(), adapter, func(ctx context.Context) (v4.ManagedChannel, error) {
				return adapter.UpdateChannel(ctx, v4.UpdateChannelAdapterInput{
					UpdateChannelInput: v4.UpdateChannelInput{
						NamespacedID: legacyChannel.NamespacedID,
						Name:         new("shared"),
						Config:       v4.WebhookConfigUpdate{URL: new("https://example.com/shared")},
					},
				})
			})
			require.NoError(t, err)

			actual, err := legacy.GetChannel(t.Context(), notification.GetChannelInput(legacyChannel.NamespacedID))
			require.NoError(t, err)
			require.Equal(t, "shared", actual.Name)
			require.Equal(t, "https://example.com/shared", actual.Config.WebHook.URL)
			require.Equal(t, legacyChannel.Config.WebHook.CustomHeaders, actual.Config.WebHook.CustomHeaders)
			require.Equal(t, legacyChannel.Config.WebHook.SigningSecret, actual.Config.WebHook.SigningSecret)

			stored, err := client.NotificationChannel.Get(t.Context(), legacyChannel.ID)
			require.NoError(t, err)
			require.Equal(t, 7, stored.Generation)
			require.Equal(t, notification.ChannelReconcileStatusInSync, stored.ReconcileStatus)
			require.NotNil(t, stored.ReconcileNextAt)
			require.Equal(t, nextAt, stored.ReconcileNextAt.UTC())

			assigned, err := stored.QueryRules().Only(t.Context())
			require.NoError(t, err)
			require.Equal(t, legacyRule.ID, assigned.ID)
		})

		sharedEvent, err := adapter.GetEvent(t.Context(), v4.GetEventInput{
			NamespacedID: legacyEvent.NamespacedID,
		})
		require.NoError(t, err)
		require.Equal(t, legacyEvent.ID, sharedEvent.ID)
		require.Nil(t, sharedEvent.RuleSnapshot)

		t.Run("SharedRuleRelationships", func(t *testing.T) {
			// Given a V1 Rule with a Channel assignment and an existing Event.
			annotations := models.Annotations{"test": true}
			require.NoError(t, client.NotificationRule.UpdateOneID(legacyRule.ID).SetAnnotations(annotations).Exec(t.Context()))

			// When V4 updates and deletes the Rule, then both historical relationships survive.
			updated, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.Rule, error) {
				return adapter.UpdateRule(ctx, v4.UpdateRuleInput{
					NamespacedID: legacyRule.NamespacedID,
					Name:         new("shared rule"),
				})
			})
			require.NoError(t, err)
			require.Equal(t, 2, updated.Revision)
			require.Equal(t, annotations, updated.Annotations)

			err = transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
				return adapter.DeleteRule(ctx, v4.DeleteRuleInput{
					NamespacedID: legacyRule.NamespacedID,
				})
			})
			require.NoError(t, err)

			stored, err := client.NotificationRule.Get(t.Context(), legacyRule.ID)
			require.NoError(t, err)
			require.NotNil(t, stored.DeletedAt)
			require.Equal(t, updated.Revision, stored.Revision)
			require.Equal(t, annotations, stored.Annotations)

			assigned, err := stored.QueryChannels().Only(t.Context())
			require.NoError(t, err)
			require.Equal(t, legacyChannel.ID, assigned.ID)

			historical, err := stored.QueryEvents().Only(t.Context())
			require.NoError(t, err)
			require.Equal(t, legacyEvent.ID, historical.ID)
		})

		t.Run("DeliveryStorage", func(t *testing.T) {
			// Given a V1-created destination in shared storage.
			identity := v4.GetEventDeliveryStatusInput{
				Namespace: namespace,
				EventID:   legacyEvent.ID,
				ChannelID: legacyChannel.ID,
			}
			status, err := adapter.GetEventDeliveryStatus(t.Context(), identity)
			require.NoError(t, err)
			require.Equal(t, v4.EventDeliveryStatusStatePending, status.State)
			require.Equal(t, 1, status.DispatchGeneration)
			require.Nil(t, status.NextAttempt)

			listed, err := adapter.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{
				ListInput: v4.ListInput{
					Namespace: namespace,
				},
				EventID:   &filter.FilterULID{FilterString: filter.FilterString{Eq: new(legacyEvent.ID)}},
				ChannelID: &filter.FilterULID{FilterString: filter.FilterString{Eq: new(legacyChannel.ID)}},
			})
			require.NoError(t, err)
			require.Len(t, listed.Items, 1)
			require.Nil(t, listed.Items[0].NextAttempt)

			t.Run("LegacyAttemptsAndScheduling", func(t *testing.T) {
				// When V1 records an attempt, V4 must preserve its response and normalize only the attempt state.
				at := time.Now().UTC().Truncate(time.Microsecond)
				nextAt := at.Add(time.Minute)
				attempt := notification.EventDeliveryAttempt{
					State:     notification.EventDeliveryStatusStateFailed,
					Timestamp: at,
					Response: notification.EventDeliveryAttemptResponse{
						StatusCode: new(503),
						Body:       "retry later",
						Duration:   123456789 * time.Nanosecond,
						URL:        new("https://example.com/legacy"),
					},
				}
				_, err := legacy.UpdateEventDeliveryStatus(t.Context(), notification.UpdateEventDeliveryStatusInput{
					NamespacedID: status.NamespacedID,
					State:        notification.EventDeliveryStatusStateSending,
					Reason:       "retrying",
					Attempts:     []notification.EventDeliveryAttempt{attempt},
					NextAttempt:  &nextAt,
					Annotations:  models.Annotations{"legacy": true},
				})
				require.NoError(t, err)

				data := v4.ProviderDataCollection{"svix": {"message_id": "existing-message"}}
				before, err := client.NotificationEventDeliveryStatus.UpdateOneID(status.ID).
					SetDispatchGeneration(7).SetDispatchQueuedAt(at).SetProviderData(data).Save(t.Context())
				require.NoError(t, err)

				actual, err := adapter.GetEventDeliveryStatus(t.Context(), identity)
				require.NoError(t, err)
				require.Equal(t, status.ID, actual.ID)
				require.Equal(t, before.CreatedAt.UTC(), actual.CreatedAt)
				require.Equal(t, before.UpdatedAt.UTC(), actual.UpdatedAt)
				require.Equal(t, v4.EventDeliveryStatusStateSending, actual.State)
				require.Equal(t, data, actual.ProviderData)
				require.Equal(t, &nextAt, actual.NextAttempt)

				listed, err := adapter.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{
					ListInput: v4.ListInput{
						Namespace: namespace,
					},
					EventID:   &filter.FilterULID{FilterString: filter.FilterString{Eq: new(legacyEvent.ID)}},
					ChannelID: &filter.FilterULID{FilterString: filter.FilterString{Eq: new(legacyChannel.ID)}},
				})
				require.NoError(t, err)
				require.Len(t, listed.Items, 1)
				require.Equal(t, &nextAt, listed.Items[0].NextAttempt)

				require.Len(t, actual.Attempts, 1)
				require.Equal(t, v4.EventDeliveryStatusStateFailed, actual.Attempts[0].State)
				require.Equal(t, at, actual.Attempts[0].Timestamp)
				require.JSONEq(t, `{"status_code":503,"body":"retry later","duration":123456789,"url":"https://example.com/legacy"}`, string(actual.Attempts[0].Response))

				// Then a V4 partial update leaves scheduling and the existing JSON untouched.
				_, err = transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.EventDeliveryStatus, error) {
					return adapter.UpdateEventDeliveryStatus(ctx, v4.UpdateEventDeliveryStatusInput{
						NamespacedID: status.NamespacedID,
						Reason:       new("observed"),
					})
				})
				require.NoError(t, err)

				after, err := client.NotificationEventDeliveryStatus.Get(t.Context(), status.ID)
				require.NoError(t, err)
				require.Equal(t, before.Attempts, after.Attempts)
				require.Equal(t, before.DispatchQueuedAt, after.DispatchQueuedAt)
				require.Equal(t, before.NextAttemptAt, after.NextAttemptAt)
				require.Equal(t, before.DispatchGeneration, after.DispatchGeneration)
				require.Equal(t, before.ProviderData, after.ProviderData)
				require.Equal(t, before.Annotations, after.Annotations)

				// When V4 replaces attempts, V1 can still read the shared envelope and known response fields.
				actual.Attempts[0].ProviderData = v4.ProviderDataCollection{"svix": {"attempt_id": "attempt-1"}}
				updated, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.EventDeliveryStatus, error) {
					return adapter.UpdateEventDeliveryStatus(ctx, v4.UpdateEventDeliveryStatusInput{
						NamespacedID: status.NamespacedID,
						Attempts:     &actual.Attempts,
					})
				})
				require.NoError(t, err)
				require.Equal(t, actual.Attempts[0].ProviderData, updated.Attempts[0].ProviderData)
				require.Equal(t, &nextAt, updated.NextAttempt)
				require.JSONEq(t, string(actual.Attempts[0].Response), string(updated.Attempts[0].Response))

				compatible, err := legacy.GetEventDeliveryStatus(t.Context(), notification.GetEventDeliveryStatusInput{
					NamespacedID: status.NamespacedID,
				})
				require.NoError(t, err)
				require.Equal(t, []notification.EventDeliveryAttempt{attempt}, compatible.Attempts)
				require.Equal(t, nextAt, *compatible.NextAttempt)

				stored, err := client.NotificationEventDeliveryStatus.Get(t.Context(), status.ID)
				require.NoError(t, err)
				require.JSONEq(t, fmt.Sprintf(`[{"state":"FAILED","timestamp":%q,"response":%s,"provider_data":{"svix":{"attempt_id":"attempt-1"}}}]`, at.Format(time.RFC3339Nano), actual.Attempts[0].Response), string(stored.Attempts))
			})

			t.Run("V4DestinationsVisibleToV1", func(t *testing.T) {
				// Given an existing Event, when V4 adds an explicit destination, then V1's Event expansion sees the join.
				err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
					return adapter.CreateEventDeliveryStatuses(ctx, v4.CreateEventDeliveryStatusInput{
						DispatchQueuedAt:   time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC),
						Namespace:          namespace,
						EventID:            legacyEvent.ID,
						ChannelID:          currentChannel.ID,
						State:              v4.EventDeliveryStatusStatePending,
						DispatchGeneration: 1,
					})
				})
				require.NoError(t, err)

				created, err := adapter.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{
					Namespace: namespace,
					EventID:   legacyEvent.ID,
					ChannelID: currentChannel.ID,
				})
				require.NoError(t, err)

				expanded, err := legacy.GetEvent(t.Context(), notification.GetEventInput{
					Namespace: namespace,
					ID:        legacyEvent.ID,
					Expand:    &notification.EventExpand{DeliveryStatus: true},
				})
				require.NoError(t, err)
				require.Len(t, expanded.DeliveryStatus, 2)
				require.ElementsMatch(t, []string{status.ID, created.ID}, []string{expanded.DeliveryStatus[0].ID, expanded.DeliveryStatus[1].ID})

				filtered, err := legacy.ListEvents(t.Context(), notification.ListEventsInput{
					Namespaces:     []string{namespace},
					ID:             &filter.FilterULID{Eq: new(legacyEvent.ID)},
					DeliveryStatus: &filter.FilterString{Eq: new("pending")},
				})
				require.NoError(t, err)
				require.Len(t, filtered.Items, 1)
				require.Equal(t, legacyEvent.ID, filtered.Items[0].ID)
			})

			t.Run("ExistingV1DestinationConflicts", func(t *testing.T) {
				// When V4 repeats a V1-created pair, then the shared unique index prevents a second delivery.
				err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
					return adapter.CreateEventDeliveryStatuses(ctx, v4.CreateEventDeliveryStatusInput{
						DispatchQueuedAt:   time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC),
						Namespace:          namespace,
						EventID:            legacyEvent.ID,
						ChannelID:          legacyChannel.ID,
						State:              v4.EventDeliveryStatusStatePending,
						DispatchGeneration: 1,
					})
				})
				require.ErrorAs(t, err, new(*models.GenericConflictError))

				actual, err := adapter.GetEventDeliveryStatus(t.Context(), identity)
				require.NoError(t, err)
				require.Equal(t, status.ID, actual.ID)
				require.Equal(t, v4.EventDeliveryStatusStateSending, actual.State)
				require.Equal(t, 7, actual.DispatchGeneration)
			})
		})
	})

	t.Run("Delivery", func(t *testing.T) {
		// Given an Event and explicit destinations created through the V4 adapters.
		namespace := ulid.Make().String()
		event, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.Event, error) {
			return adapter.CreateEvent(ctx, v4.CreateEventInput{
				Namespace: namespace,
				EventType: v4.EventType{
					Name:    "invoice.created",
					Version: 1,
				},
				Payload: json.RawMessage(`{}`),
			})
		})
		require.NoError(t, err)

		channels := make([]*v4.WebhookChannel, 0, 3)
		for range 3 {
			channel, err := adapter.CreateChannel(t.Context(), v4.CreateChannelAdapterInput{
				CreateChannelInput: v4.CreateChannelInput{
					Namespace:   namespace,
					Name:        "delivery",
					ChannelType: v4.ChannelTypeWebhook,
					Config:      v4.WebhookConfig{URL: "https://example.com/webhook"},
				},

				Generation:      1,
				ReconcileStatus: v4.ChannelReconcileStatusUnknown,
				ReconcileNextAt: time.Now().UTC(),
			})
			require.NoError(t, err)

			channels = append(channels, channel.(*v4.WebhookChannel))
		}

		create := v4.CreateEventDeliveryStatusInput{
			DispatchQueuedAt:   time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC),
			Namespace:          namespace,
			EventID:            event.ID,
			ChannelID:          channels[0].ID,
			State:              v4.EventDeliveryStatusStateSending,
			DispatchGeneration: 7,
		}

		identity := v4.GetEventDeliveryStatusInput{
			Namespace: namespace,
			EventID:   event.ID,
			ChannelID: channels[0].ID,
		}

		t.Run("InvalidBatch", func(t *testing.T) {
			// Given a valid destination followed by invalid input, validation must precede all writes.
			type test struct {
				name   string
				inputs []v4.CreateEventDeliveryStatusInput
			}

			cases := []test{
				{
					name:   "DuplicateDestinations",
					inputs: []v4.CreateEventDeliveryStatusInput{create, create},
				},
				{
					name:   "InvalidSecondInput",
					inputs: []v4.CreateEventDeliveryStatusInput{create, {}},
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
						return adapter.CreateEventDeliveryStatuses(ctx, tc.inputs...)
					})
					require.True(t, models.IsGenericValidationError(err))

					_, err = adapter.GetEventDeliveryStatus(t.Context(), identity)
					require.ErrorAs(t, err, new(*models.GenericNotFoundError))
				})
			}
		})

		t.Run("Create", func(t *testing.T) {
			// When destinations are persisted, then the supplied state and generation are retained.
			require.NoError(t, transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
				other := create
				other.ChannelID = channels[1].ID
				other.State = v4.EventDeliveryStatusStateFailed
				other.Reason = "channel_in_error"
				other.DispatchGeneration = 2

				return adapter.CreateEventDeliveryStatuses(ctx, create, other)
			}))

			status, err := adapter.GetEventDeliveryStatus(t.Context(), identity)
			require.NoError(t, err)
			require.NotEmpty(t, status.ID)
			require.Equal(t, event.ID, status.EventID)
			require.Equal(t, channels[0].ID, status.ChannelID)
			require.Equal(t, create.State, status.State)
			require.Equal(t, create.DispatchGeneration, status.DispatchGeneration)
			require.False(t, status.CreatedAt.IsZero())
			require.False(t, status.UpdatedAt.IsZero())

			failed, err := adapter.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{
				Namespace: namespace,
				EventID:   event.ID,
				ChannelID: channels[1].ID,
			})
			require.NoError(t, err)
			require.Equal(t, v4.EventDeliveryStatusStateFailed, failed.State)
			require.Equal(t, "channel_in_error", failed.Reason)
			require.Equal(t, 2, failed.DispatchGeneration)
			require.Empty(t, failed.Attempts)

			joined, err := client.NotificationEvent.Query().Where(eventdb.ID(event.ID)).QueryDeliveryStatuses().IDs(t.Context())
			require.NoError(t, err)
			require.Len(t, joined, 2)
			require.Contains(t, joined, status.ID)

			t.Run("DuplicateRollsBackBatch", func(t *testing.T) {
				// Given one new and one existing pair, when inserted together, then neither existing state nor the set changes.
				input := create
				input.ChannelID = channels[2].ID
				err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
					return adapter.CreateEventDeliveryStatuses(ctx, input, create)
				})
				require.ErrorAs(t, err, new(*models.GenericConflictError))

				_, err = adapter.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{
					Namespace: namespace,
					EventID:   event.ID,
					ChannelID: channels[2].ID,
				})
				require.ErrorAs(t, err, new(*models.GenericNotFoundError))

				unchanged, err := adapter.GetEventDeliveryStatus(t.Context(), identity)
				require.NoError(t, err)
				require.Equal(t, status, unchanged)

				after, err := client.NotificationEvent.Query().Where(eventdb.ID(event.ID)).QueryDeliveryStatuses().IDs(t.Context())
				require.NoError(t, err)
				require.ElementsMatch(t, joined, after)
			})

			t.Run("JoinRollback", func(t *testing.T) {
				// Given an existing Event, when destination creation is rolled back, its legacy join must also disappear.
				abort := errors.New("abort destination creation")
				input := create
				input.ChannelID = channels[2].ID
				err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
					if err := adapter.CreateEventDeliveryStatuses(ctx, input); err != nil {
						return err
					}

					return abort
				})
				require.ErrorIs(t, err, abort)

				after, err := client.NotificationEvent.Query().Where(eventdb.ID(event.ID)).QueryDeliveryStatuses().IDs(t.Context())
				require.NoError(t, err)
				require.ElementsMatch(t, joined, after)

				_, err = adapter.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{
					Namespace: namespace,
					EventID:   event.ID,
					ChannelID: channels[2].ID,
				})
				require.ErrorAs(t, err, new(*models.GenericNotFoundError))
			})

			t.Run("Update", func(t *testing.T) {
				// Given provider observations, when supplied, then their opaque response and provider data round-trip.
				attempts := []v4.EventDeliveryAttempt{
					{
						State:        v4.EventDeliveryStatusStateSuccess,
						Timestamp:    time.Now().UTC().Truncate(time.Microsecond),
						Response:     json.RawMessage(`{"custom":{"code":204,"sequence":9007199254740993},"truncated":false}`),
						ProviderData: v4.ProviderDataCollection{"svix": {"attempt_id": "attempt"}},
					},
				}
				data := v4.ProviderDataCollection{"svix": {"message_id": "message"}, "other": {"key": "value"}}
				annotations := models.Annotations{"test": true}
				update := v4.UpdateEventDeliveryStatusInput{
					NamespacedID: status.NamespacedID,
					State:        new(v4.EventDeliveryStatusStateSuccess),
					Reason:       new("delivered"),
					Attempts:     &attempts,
					ProviderData: &data,
					Annotations:  &annotations,
				}

				updated, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.EventDeliveryStatus, error) {
					return adapter.UpdateEventDeliveryStatus(ctx, update)
				})
				require.NoError(t, err)
				require.Equal(t, create.DispatchGeneration, updated.DispatchGeneration)
				require.Equal(t, *update.State, updated.State)
				require.Equal(t, "delivered", updated.Reason)
				require.Equal(t, data, updated.ProviderData)
				require.Equal(t, annotations, updated.Annotations)
				require.Len(t, updated.Attempts, 1)
				require.Equal(t, attempts[0].Timestamp, updated.Attempts[0].Timestamp)
				require.Equal(t, attempts[0].ProviderData, updated.Attempts[0].ProviderData)
				require.JSONEq(t, string(attempts[0].Response), string(updated.Attempts[0].Response))

				var response map[string]any
				decoder := json.NewDecoder(bytes.NewReader(updated.Attempts[0].Response))
				decoder.UseNumber()
				require.NoError(t, decoder.Decode(&response))
				require.Equal(t, json.Number("9007199254740993"), response["custom"].(map[string]any)["sequence"])

				fetched, err := adapter.GetEventDeliveryStatus(t.Context(), identity)
				require.NoError(t, err)
				require.Equal(t, updated, fetched)

				t.Run("PreserveOmittedFields", func(t *testing.T) {
					// When only generation is supplied, then the adapter stores that exact value without touching history.
					actual, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.EventDeliveryStatus, error) {
						return adapter.UpdateEventDeliveryStatus(ctx, v4.UpdateEventDeliveryStatusInput{
							NamespacedID:       status.NamespacedID,
							DispatchGeneration: new(9),
						})
					})
					require.NoError(t, err)

					expected := *updated
					expected.DispatchGeneration = 9
					expected.UpdatedAt = actual.UpdatedAt
					require.Equal(t, &expected, actual)
				})

				t.Run("EmptyResponse", func(t *testing.T) {
					// Given an omitted response, nil and an empty byte slice are both valid.
					type test struct {
						name     string
						response json.RawMessage
					}

					cases := []test{
						{
							name:     "nil",
							response: nil,
						},
						{
							name:     "empty",
							response: json.RawMessage{},
						},
					}

					for _, tc := range cases {
						t.Run(tc.name, func(t *testing.T) {
							actual, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.EventDeliveryStatus, error) {
								return adapter.UpdateEventDeliveryStatus(ctx, v4.UpdateEventDeliveryStatusInput{
									NamespacedID: status.NamespacedID,
									Attempts: &[]v4.EventDeliveryAttempt{
										{
											State:     v4.EventDeliveryStatusStateFailed,
											Timestamp: attempts[0].Timestamp,
											Response:  tc.response,
										},
									},
								})
							})
							require.NoError(t, err)
							require.Len(t, actual.Attempts, 1)
							require.JSONEq(t, "null", string(actual.Attempts[0].Response))

							fetched, err := adapter.GetEventDeliveryStatus(t.Context(), identity)
							require.NoError(t, err)
							require.Equal(t, actual.Attempts, fetched.Attempts)
						})
					}
				})

				t.Run("ReplaceCollections", func(t *testing.T) {
					// When new collections are supplied, then old keys and attempts are replaced rather than merged.
					actual, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.EventDeliveryStatus, error) {
						return adapter.UpdateEventDeliveryStatus(ctx, v4.UpdateEventDeliveryStatusInput{
							NamespacedID: status.NamespacedID,
							Attempts: &[]v4.EventDeliveryAttempt{
								{
									State:     v4.EventDeliveryStatusStateFailed,
									Timestamp: attempts[0].Timestamp,
								},
							},
							ProviderData: &v4.ProviderDataCollection{"svix": {"message_id": "replacement"}},
							Annotations:  &models.Annotations{"replacement": true},
						})
					})
					require.NoError(t, err)
					require.Len(t, actual.Attempts, 1)
					require.Equal(t, v4.EventDeliveryStatusStateFailed, actual.Attempts[0].State)
					require.Equal(t, v4.ProviderDataCollection{"svix": {"message_id": "replacement"}}, actual.ProviderData)
					require.Equal(t, models.Annotations{"replacement": true}, actual.Annotations)
				})

				type test struct {
					name  string
					empty bool
				}

				cases := []test{
					{
						name:  "NilCollections",
						empty: false,
					},
					{
						name:  "EmptyCollections",
						empty: true,
					},
				}

				for _, tc := range cases {
					t.Run(tc.name, func(t *testing.T) {
						// Given nonempty collections, when explicitly cleared, then all omitted scalar fields survive.
						_, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.EventDeliveryStatus, error) {
							return adapter.UpdateEventDeliveryStatus(ctx, update)
						})
						require.NoError(t, err)

						clearInput := v4.UpdateEventDeliveryStatusInput{
							NamespacedID: status.NamespacedID,
							Reason:       new(""),
							Attempts:     new([]v4.EventDeliveryAttempt),
							ProviderData: new(v4.ProviderDataCollection),
							Annotations:  new(models.Annotations),
						}

						if tc.empty {
							clearInput.Attempts = &[]v4.EventDeliveryAttempt{}
							clearInput.ProviderData = &v4.ProviderDataCollection{}
							clearInput.Annotations = &models.Annotations{}
						}

						actual, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.EventDeliveryStatus, error) {
							return adapter.UpdateEventDeliveryStatus(ctx, clearInput)
						})
						require.NoError(t, err)
						require.Empty(t, actual.Reason)
						require.Empty(t, actual.Attempts)
						require.Empty(t, actual.ProviderData)
						require.Empty(t, actual.Annotations)
						require.Equal(t, v4.EventDeliveryStatusStateSuccess, actual.State)
					})
				}
			})

			t.Run("ReadAndUpdateIsolation", func(t *testing.T) {
				// Given foreign or missing identities, when read or updated, then no stored destination is exposed or changed.
				type test struct {
					name string
					id   models.NamespacedID
				}

				cases := []test{
					{
						name: "ForeignNamespace",
						id: models.NamespacedID{
							Namespace: ulid.Make().String(),
							ID:        status.ID,
						},
					},
					{
						name: "MissingID",
						id: models.NamespacedID{
							Namespace: namespace,
							ID:        ulid.Make().String(),
						},
					},
				}

				for _, tc := range cases {
					t.Run(tc.name, func(t *testing.T) {
						_, err := adapter.UpdateEventDeliveryStatus(t.Context(), v4.UpdateEventDeliveryStatusInput{
							NamespacedID: tc.id,
							Reason:       new("no change"),
						})
						require.ErrorAs(t, err, new(*models.GenericNotFoundError))
					})
				}

				type readTest struct {
					name  string
					input v4.GetEventDeliveryStatusInput
				}

				readCases := []readTest{
					{
						name: "ForeignNamespace",
						input: v4.GetEventDeliveryStatusInput{
							Namespace: ulid.Make().String(),
							EventID:   event.ID,
							ChannelID: channels[0].ID,
						},
					},
					{
						name: "MissingPair",
						input: v4.GetEventDeliveryStatusInput{
							Namespace: namespace,
							EventID:   event.ID,
							ChannelID: channels[2].ID,
						},
					},
				}

				for _, tc := range readCases {
					t.Run(tc.name, func(t *testing.T) {
						_, err := adapter.GetEventDeliveryStatus(t.Context(), tc.input)
						require.ErrorAs(t, err, new(*models.GenericNotFoundError))
					})
				}
			})

			t.Run("RollbackAndLocking", func(t *testing.T) {
				// Given an existing delivery, when the caller rolls back, then its update is undone.
				before, err := adapter.GetEventDeliveryStatus(t.Context(), identity)
				require.NoError(t, err)

				abort := errors.New("abort delivery update")
				err = transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
					_, err := adapter.UpdateEventDeliveryStatus(ctx, v4.UpdateEventDeliveryStatusInput{
						NamespacedID: status.NamespacedID,
						Reason:       new("rollback"),
					})
					require.NoError(t, err)

					return abort
				})
				require.ErrorIs(t, err, abort)

				after, err := adapter.GetEventDeliveryStatus(t.Context(), identity)
				require.NoError(t, err)
				require.Equal(t, before, after)

				// When a second updater competes for the row, then it waits for the caller's transaction.
				err = transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
					_, err := adapter.UpdateEventDeliveryStatus(ctx, v4.UpdateEventDeliveryStatusInput{
						NamespacedID: status.NamespacedID,
						Reason:       new("locked"),
					})
					require.NoError(t, err)

					competing, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
					defer cancel()
					_, err = transaction.Run(competing, adapter, func(ctx context.Context) (*v4.EventDeliveryStatus, error) {
						return adapter.UpdateEventDeliveryStatus(ctx, v4.UpdateEventDeliveryStatusInput{
							NamespacedID:       status.NamespacedID,
							DispatchGeneration: new(10),
						})
					})
					require.Error(t, err)
					require.ErrorIs(t, competing.Err(), context.DeadlineExceeded)

					return nil
				})
				require.NoError(t, err)

				updated, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.EventDeliveryStatus, error) {
					return adapter.UpdateEventDeliveryStatus(ctx, v4.UpdateEventDeliveryStatusInput{
						NamespacedID:       status.NamespacedID,
						DispatchGeneration: new(10),
					})
				})
				require.NoError(t, err)
				require.Equal(t, "locked", updated.Reason)
				require.EqualValues(t, 10, updated.DispatchGeneration)
			})

			t.Run("List", func(t *testing.T) {
				// Given two persisted destinations, when filters combine, then only the matching status remains.
				result, err := adapter.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{
					ListInput: v4.ListInput{
						Namespace: namespace,
					},
					EventID:   &filter.FilterULID{Eq: new(event.ID)},
					ChannelID: &filter.FilterULID{Eq: new(channels[1].ID)},
					State:     &filter.FilterString{Eq: new("failed")},
				})
				require.NoError(t, err)
				require.Len(t, result.Items, 1)
				require.Equal(t, channels[1].ID, result.Items[0].ChannelID)

				unknown, err := adapter.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{
					ListInput: v4.ListInput{
						Namespace: namespace,
					},
					State: &filter.FilterString{Eq: new("unknown")},
				})
				require.NoError(t, err)
				require.Empty(t, unknown.Items)

				foreign, err := adapter.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{
					ListInput: v4.ListInput{
						Namespace: ulid.Make().String(),
					},
				})
				require.NoError(t, err)
				require.Empty(t, foreign.Items)

				// When paging, then each destination appears once without a cursor loop.
				input := v4.ListEventDeliveryStatusesInput{
					ListInput: v4.ListInput{
						Namespace: namespace,
						Limit:     new(1),
					},
				}
				seen := make(map[string]bool)
				for range 4 {
					page, err := adapter.ListEventDeliveryStatuses(t.Context(), input)
					require.NoError(t, err)

					for _, item := range page.Items {
						require.False(t, seen[item.ID])

						seen[item.ID] = true
					}

					if page.NextCursor == nil {
						break
					}

					input.Cursor = page.NextCursor
				}

				require.Len(t, seen, 2)
			})

			t.Run("TracingAndCancellation", func(t *testing.T) {
				// Given a caller span, when operations execute, then each operation is traced with the same parent.
				ctx, parent := tracerProvider.Tracer("test").Start(t.Context(), "delivery caller")
				defer parent.End()
				start := len(recorder.Ended())
				require.NoError(t, adapter.CreateEventDeliveryStatuses(ctx))

				_, err := adapter.GetEventDeliveryStatus(ctx, identity)
				require.NoError(t, err)

				_, err = adapter.ListEventDeliveryStatuses(ctx, v4.ListEventDeliveryStatusesInput{
					ListInput: v4.ListInput{
						Namespace: namespace,
					},
				})
				require.NoError(t, err)

				_, err = transaction.Run(ctx, adapter, func(ctx context.Context) (*v4.EventDeliveryStatus, error) {
					return adapter.UpdateEventDeliveryStatus(ctx, v4.UpdateEventDeliveryStatusInput{
						NamespacedID: status.NamespacedID,
						Reason:       new("traced"),
					})
				})
				require.NoError(t, err)

				spans := recorder.Ended()[start:]
				require.Len(t, spans, 4)

				names := make(map[string]bool)
				for _, span := range spans {
					require.Equal(t, parent.SpanContext().SpanID(), span.Parent().SpanID())

					names[span.Name()] = true
				}

				require.Len(t, names, 4)

				// Given a canceled caller, then database operations preserve the cancellation cause.
				canceled, cancel := context.WithCancel(t.Context())
				cancel()
				type test struct {
					name string
					call func() error
				}

				calls := []test{
					{
						name: "Create",
						call: func() error {
							return adapter.CreateEventDeliveryStatuses(canceled, create)
						},
					},
					{
						name: "Get",
						call: func() error {
							_, err := adapter.GetEventDeliveryStatus(canceled, identity)

							return err
						},
					},
					{
						name: "List",
						call: func() error {
							_, err := adapter.ListEventDeliveryStatuses(canceled, v4.ListEventDeliveryStatusesInput{
								ListInput: v4.ListInput{
									Namespace: namespace,
								},
							})

							return err
						},
					},
					{
						name: "Update",
						call: func() error {
							_, err := adapter.UpdateEventDeliveryStatus(canceled, v4.UpdateEventDeliveryStatusInput{
								NamespacedID: status.NamespacedID,
								Reason:       new("canceled"),
							})

							return err
						},
					},
				}

				for _, tc := range calls {
					t.Run(tc.name, func(t *testing.T) {
						require.ErrorIs(t, tc.call(), context.Canceled)
					})
				}
			})

			t.Run("DeletedChannelHistory", func(t *testing.T) {
				// When a Channel is soft-deleted, then its existing delivery remains readable.
				require.NoError(t, transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
					return adapter.DeleteChannel(ctx, v4.DeleteChannelAdapterInput{
						DeleteChannelInput: v4.DeleteChannelInput{
							NamespacedID: channels[0].NamespacedID,
						},

						Generation:      1,
						ReconcileStatus: v4.ChannelReconcileStatusUnknown,
						ReconcileNextAt: time.Now().UTC(),
					})
				}))

				actual, err := adapter.GetEventDeliveryStatus(t.Context(), identity)
				require.NoError(t, err)
				require.Equal(t, status.ID, actual.ID)
			})
		})

		t.Run("EmptyAttemptStorage", func(t *testing.T) {
			// Given the shared column's three empty forms, reads and unrelated writes must preserve their stored form.
			identity := v4.GetEventDeliveryStatusInput{
				Namespace: namespace,
				EventID:   event.ID,
				ChannelID: channels[1].ID,
			}
			status, err := adapter.GetEventDeliveryStatus(t.Context(), identity)
			require.NoError(t, err)

			type test struct {
				name     string
				attempts json.RawMessage
			}

			cases := []test{
				{
					name:     "SQLNull",
					attempts: nil,
				},
				{
					name:     "JSONNull",
					attempts: json.RawMessage(`null`),
				},
				{
					name:     "EmptyArray",
					attempts: json.RawMessage(`[]`),
				},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					update := client.NotificationEventDeliveryStatus.UpdateOneID(status.ID)
					if tc.attempts == nil {
						update.ClearAttempts()
					} else {
						update.SetAttempts(tc.attempts)
					}

					before, err := update.Save(t.Context())
					require.NoError(t, err)

					actual, err := adapter.GetEventDeliveryStatus(t.Context(), identity)
					require.NoError(t, err)
					require.Empty(t, actual.Attempts)

					_, err = transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.EventDeliveryStatus, error) {
						return adapter.UpdateEventDeliveryStatus(ctx, v4.UpdateEventDeliveryStatusInput{
							NamespacedID: status.NamespacedID,
							Reason:       new(tc.name),
						})
					})
					require.NoError(t, err)

					after, err := client.NotificationEventDeliveryStatus.Get(t.Context(), status.ID)
					require.NoError(t, err)
					require.Equal(t, before.Attempts, after.Attempts)
				})
			}
		})

		t.Run("MissingAndForeignReferences", func(t *testing.T) {
			// Given valid IDs in another namespace, when used as destinations, then no partial batch is persisted.
			foreignNamespace := ulid.Make().String()
			foreign, err := adapter.CreateChannel(t.Context(), v4.CreateChannelAdapterInput{
				CreateChannelInput: v4.CreateChannelInput{
					Namespace:   foreignNamespace,
					Name:        "foreign",
					ChannelType: v4.ChannelTypeWebhook,
					Config:      v4.WebhookConfig{URL: "https://example.com/foreign"},
				},

				Generation:      1,
				ReconcileStatus: v4.ChannelReconcileStatusUnknown,
				ReconcileNextAt: time.Now().UTC(),
			})
			require.NoError(t, err)

			type test struct {
				name  string
				input v4.CreateEventDeliveryStatusInput
			}

			cases := []test{
				{
					name: "MissingEvent",
					input: v4.CreateEventDeliveryStatusInput{
						DispatchQueuedAt:   time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC),
						Namespace:          namespace,
						EventID:            ulid.Make().String(),
						ChannelID:          channels[2].ID,
						State:              "pending",
						DispatchGeneration: 1,
					},
				},
				{
					name: "ForeignEvent",
					input: v4.CreateEventDeliveryStatusInput{
						DispatchQueuedAt:   time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC),
						Namespace:          foreignNamespace,
						EventID:            event.ID,
						ChannelID:          foreign.(*v4.WebhookChannel).ID,
						State:              "pending",
						DispatchGeneration: 1,
					},
				},
				{
					name: "MissingChannel",
					input: v4.CreateEventDeliveryStatusInput{
						DispatchQueuedAt:   time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC),
						Namespace:          namespace,
						EventID:            event.ID,
						ChannelID:          ulid.Make().String(),
						State:              "pending",
						DispatchGeneration: 1,
					},
				},
				{
					name: "ForeignChannel",
					input: v4.CreateEventDeliveryStatusInput{
						DispatchQueuedAt:   time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC),
						Namespace:          namespace,
						EventID:            event.ID,
						ChannelID:          foreign.(*v4.WebhookChannel).ID,
						State:              "pending",
						DispatchGeneration: 1,
					},
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
						valid := create
						valid.ChannelID = channels[2].ID

						return adapter.CreateEventDeliveryStatuses(ctx, valid, tc.input)
					})
					require.ErrorAs(t, err, new(*models.GenericNotFoundError))

					_, err = adapter.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{
						Namespace: namespace,
						EventID:   event.ID,
						ChannelID: channels[2].ID,
					})
					require.ErrorAs(t, err, new(*models.GenericNotFoundError))
				})
			}
		})

		t.Run("EventTransactionRollback", func(t *testing.T) {
			// Given an Event and destinations in one transaction, when the caller aborts, then all writes roll back.
			abort := errors.New("abort event creation")
			var created *v4.Event
			err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
				var err error
				created, err = adapter.CreateEvent(ctx, v4.CreateEventInput{
					Namespace: namespace,
					EventType: event.EventType,
					Payload:   json.RawMessage(`{}`),
				})
				if err != nil {
					return err
				}

				if err := adapter.CreateEventDeliveryStatuses(ctx, v4.CreateEventDeliveryStatusInput{
					DispatchQueuedAt:   time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC),
					Namespace:          namespace,
					EventID:            created.ID,
					ChannelID:          channels[2].ID,
					State:              "pending",
					DispatchGeneration: 1,
				}); err != nil {
					return err
				}

				return abort
			})
			require.ErrorIs(t, err, abort)

			_, err = adapter.GetEvent(t.Context(), v4.GetEventInput{
				NamespacedID: created.NamespacedID,
			})
			require.ErrorAs(t, err, new(*models.GenericNotFoundError))

			statuses, err := adapter.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{
				ListInput: v4.ListInput{
					Namespace: namespace,
				},
				EventID: &filter.FilterULID{Eq: new(created.ID)},
			})
			require.NoError(t, err)
			require.Empty(t, statuses.Items)
		})
	})

	t.Run("Event", func(t *testing.T) {
		eventType := v4.EventType{
			Name:    "billing.invoice.created",
			Version: 1,
		}
		createEvent := func(t *testing.T, input v4.CreateEventInput) *v4.Event {
			t.Helper()

			event, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.Event, error) {
				return adapter.CreateEvent(ctx, input)
			})
			require.NoError(t, err)

			return event
		}

		t.Run("Create", func(t *testing.T) {
			// Given a system Event with opaque content and producer annotations.
			input := v4.CreateEventInput{
				Namespace:   ulid.Make().String(),
				EventType:   eventType,
				Payload:     json.RawMessage(`{"invoice_id":"invoice-1","amount":123}`),
				Annotations: models.Annotations{"source": "test"},
			}

			// When persisted, then it needs neither a Rule nor a delivery destination.
			created := createEvent(t, input)
			require.NotEmpty(t, created.ID)
			require.False(t, created.CreatedAt.IsZero())
			require.Equal(t, input.EventType, created.EventType)
			require.JSONEq(t, string(input.Payload), string(created.Payload))
			require.Equal(t, input.Annotations, created.Annotations)
			require.Nil(t, created.RuleSnapshot)

			stored, err := client.NotificationEvent.Get(t.Context(), created.ID)
			require.NoError(t, err)

			statuses, err := stored.QueryDeliveryStatuses().Count(t.Context())
			require.NoError(t, err)
			require.Zero(t, statuses)

			require.Empty(t, stored.RuleID)

			t.Run("GetWithProviderData", func(t *testing.T) {
				// Given provider state, when read, then payload and annotations remain intact.
				data := v4.ProviderDataCollection{"svix": {"message_id": "msg_test"}}
				_, err := client.NotificationEvent.UpdateOneID(created.ID).SetProviderData(data).Save(t.Context())
				require.NoError(t, err)

				actual, err := adapter.GetEvent(t.Context(), v4.GetEventInput{
					NamespacedID: created.NamespacedID,
				})
				require.NoError(t, err)
				require.Equal(t, data, actual.ProviderData)
				require.JSONEq(t, string(created.Payload), string(actual.Payload))
				require.Equal(t, created.Annotations, actual.Annotations)
			})
		})

		t.Run("LargeAnnotationNumber", func(t *testing.T) {
			// Given a JSON number accepted by PostgreSQL but outside float64's range.
			created := createEvent(t, v4.CreateEventInput{
				Namespace:   ulid.Make().String(),
				EventType:   eventType,
				Payload:     json.RawMessage(`{}`),
				Annotations: models.Annotations{"large": json.Number("1e400")},
			})

			// When reading individually or through pagination, then no float64 decode occurs.
			actual, err := adapter.GetEvent(t.Context(), v4.GetEventInput{
				NamespacedID: created.NamespacedID,
			})
			require.NoError(t, err)

			page, err := adapter.ListEvents(t.Context(), v4.ListEventsInput{
				ListInput: v4.ListInput{
					Namespace: created.Namespace,
					Limit:     new(1),
				},
			})
			require.NoError(t, err)
			require.Len(t, page.Items, 1)

			expected := json.Number("1" + strings.Repeat("0", 400))
			require.Equal(t, expected, actual.Annotations["large"])
			require.Equal(t, expected, page.Items[0].Annotations["large"])
		})

		t.Run("RepeatedCreates", func(t *testing.T) {
			// Given identical producer input, each adapter call persists a distinct Event.
			input := v4.CreateEventInput{
				Namespace: ulid.Make().String(),
				EventType: eventType,
				Payload:   json.RawMessage(`{}`),
			}
			first := createEvent(t, input)
			second := createEvent(t, input)
			require.NotEqual(t, first.ID, second.ID)

			// An Event ID never grants access from another namespace.
			_, err := adapter.GetEvent(t.Context(), v4.GetEventInput{
				NamespacedID: models.NamespacedID{
					Namespace: ulid.Make().String(),
					ID:        first.ID,
				},
			})
			require.ErrorAs(t, err, new(*models.GenericNotFoundError))
		})

		t.Run("HistoricalPayloads", func(t *testing.T) {
			fixturesJSON, err := os.ReadFile("../../../../api/v3/handlers/notification/events/testdata/legacy_payloads.json")
			require.NoError(t, err)

			var fixtures map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(fixturesJSON, &fixtures))

			type test struct {
				name      string
				eventType v4.EventType
				legacy    notification.EventType
				prefix    string
				field     string
			}

			cases := []test{
				{
					name: "InvoiceCreated",
					eventType: v4.EventType{
						Name:    "billing.invoice.created",
						Version: 1,
					},
					legacy: notification.EventTypeInvoiceCreated,
					prefix: "invoice_",
					field:  "invoice",
				},
				{
					name: "InvoiceUpdated",
					eventType: v4.EventType{
						Name:    "billing.invoice.updated",
						Version: 1,
					},
					legacy: notification.EventTypeInvoiceUpdated,
					prefix: "invoice_",
					field:  "invoice",
				},
				{
					name: "BalanceThreshold",
					eventType: v4.EventType{
						Name:    "entitlement.balance_threshold.triggered",
						Version: 1,
					},
					legacy: notification.EventTypeBalanceThreshold,
					prefix: "balance_threshold_",
					field:  "balanceThreshold",
				},
				{
					name: "EntitlementReset",
					eventType: v4.EventType{
						Name:    "entitlement.usage_period.reset",
						Version: 1,
					},
					legacy: notification.EventTypeEntitlementReset,
					prefix: "entitlement_reset_",
					field:  "entitlementReset",
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					for name, raw := range fixtures {
						if !strings.HasPrefix(name, tc.prefix) {
							continue
						}

						t.Run(name, func(t *testing.T) {
							// Given the same snapshot in the historical and current writer formats.
							envelope, err := json.Marshal(map[string]any{
								"type":    tc.legacy,
								"version": notification.EventPayloadVersionCurrent,
								tc.field:  raw,
							})
							require.NoError(t, err)

							var typed notification.EventPayload
							require.NoError(t, json.Unmarshal(envelope, &typed))

							// The old writer serialized the typed envelope, so use that exact
							// representation rather than extra fields in the API fixtures.
							envelope, err = json.Marshal(typed)
							require.NoError(t, err)

							canonical, err := eventpayload.ToDBRawMessage(typed)
							require.NoError(t, err)

							type test struct {
								name    string
								payload json.RawMessage
							}

							formats := []test{
								{
									name:    "LegacyEnvelope",
									payload: envelope,
								},
								{
									name:    "Canonical",
									payload: canonical,
								},
							}

							for _, format := range formats {
								t.Run(format.name, func(t *testing.T) {
									// No Rule edge exists: reads must use only the captured snapshot.
									namespace := ulid.Make().String()
									stored, err := client.NotificationEvent.Create().
										SetNamespace(namespace).SetType(tc.eventType.String()).SetPayload(format.payload).
										SetCreatedAt(time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)).
										SetAnnotations(models.Annotations{"source": "historical"}).
										SetProviderData(v4.ProviderDataCollection{"svix": {"message_id": "historical-message"}}).Save(t.Context())
									require.NoError(t, err)

									before, err := client.NotificationEvent.Get(t.Context(), stored.ID)
									require.NoError(t, err)

									// When either read operation retrieves the stored Event.
									actual, err := adapter.GetEvent(t.Context(), v4.GetEventInput{
										NamespacedID: models.NamespacedID{
											Namespace: namespace,
											ID:        stored.ID,
										},
									})
									require.NoError(t, err)

									listed, err := adapter.ListEvents(t.Context(), v4.ListEventsInput{
										ListInput: v4.ListInput{
											Namespace: namespace,
										},
									})
									require.NoError(t, err)
									require.Len(t, listed.Items, 1)

									// Then both return canonical content with the original identity and metadata.
									require.Equal(t, decodeJSONWithNumbers(t, canonical), decodeJSONWithNumbers(t, actual.Payload))
									require.Equal(t, *actual, listed.Items[0])
									require.Equal(t, stored.ID, actual.ID)
									require.Equal(t, namespace, actual.Namespace)
									require.Equal(t, tc.eventType, actual.EventType)
									require.Equal(t, before.CreatedAt.UTC(), actual.CreatedAt)
									require.Equal(t, before.Annotations, actual.Annotations)
									require.Equal(t, v4.ProviderDataCollection(before.ProviderData), actual.ProviderData)
									require.Nil(t, actual.RuleSnapshot)

									after, err := client.NotificationEvent.Get(t.Context(), stored.ID)
									require.NoError(t, err)
									require.Equal(t, before.Payload, after.Payload)
									require.Equal(t, before.CreatedAt, after.CreatedAt)
									require.Equal(t, before.Annotations, after.Annotations)
									require.Equal(t, before.ProviderData, after.ProviderData)
									require.Equal(t, before.RuleID, after.RuleID)
									require.Equal(t, before.RuleSnapshot, after.RuleSnapshot)
								})
							}
						})
					}
				})
			}
		})

		t.Run("LegacyPayloadPrecision", func(t *testing.T) {
			// Given a historical snapshot with numbers that float64 cannot preserve.
			namespace := ulid.Make().String()
			payload := json.RawMessage(`{"type":"invoice.created","version":1,"invoice":{"id":"historical","largeNumber":9007199254740993,"preciseNumber":0.1234567890123456789,"metadata":{"User_Key":"kept"}}}`)
			stored, err := client.NotificationEvent.Create().SetNamespace(namespace).
				SetType(eventType.String()).SetPayload(payload).Save(t.Context())
			require.NoError(t, err)

			// When Get and List convert the payload from PostgreSQL JSONB.
			actual, err := adapter.GetEvent(t.Context(), v4.GetEventInput{
				NamespacedID: models.NamespacedID{
					Namespace: namespace,
					ID:        stored.ID,
				},
			})
			require.NoError(t, err)

			listed, err := adapter.ListEvents(t.Context(), v4.ListEventsInput{
				ListInput: v4.ListInput{
					Namespace: namespace,
				},
			})
			require.NoError(t, err)
			require.Len(t, listed.Items, 1)

			// Then unknown snapshot fields and exact numbers survive both paths.
			expected := decodeJSONWithNumbers(t, json.RawMessage(`{"id":"historical","large_number":9007199254740993,"precise_number":0.1234567890123456789,"metadata":{"User_Key":"kept"}}`))
			require.Equal(t, expected, decodeJSONWithNumbers(t, actual.Payload))
			require.Equal(t, expected, decodeJSONWithNumbers(t, listed.Items[0].Payload))
		})

		t.Run("MalformedLegacyPayload", func(t *testing.T) {
			type test struct {
				name    string
				payload string
				message string
			}

			cases := []test{
				{
					name:    "MissingSnapshot",
					payload: `{"type":"invoice.created","version":1}`,
					message: "invoice must be an object",
				},
				{
					name:    "MismatchedType",
					payload: `{"type":"invoice.updated","version":1,"invoice":{}}`,
					message: "invalid stored event payload type",
				},
				{
					name:    "NullSnapshot",
					payload: `{"type":"invoice.created","version":1,"invoice":null}`,
					message: "invoice must be an object",
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					// Given malformed persisted content with a recognized legacy discriminator.
					namespace := ulid.Make().String()
					stored, err := client.NotificationEvent.Create().SetNamespace(namespace).
						SetType(eventType.String()).SetPayload(json.RawMessage(tc.payload)).Save(t.Context())
					require.NoError(t, err)

					// When Get or List maps the row, then both reject it with resource context.
					_, err = adapter.GetEvent(t.Context(), v4.GetEventInput{
						NamespacedID: models.NamespacedID{
							Namespace: namespace,
							ID:        stored.ID,
						},
					})
					require.ErrorContains(t, err, tc.message)
					require.ErrorContains(t, err, "namespace="+namespace)
					require.ErrorContains(t, err, "id="+stored.ID)

					_, err = adapter.ListEvents(t.Context(), v4.ListEventsInput{
						ListInput: v4.ListInput{
							Namespace: namespace,
						},
					})
					require.ErrorContains(t, err, tc.message)
					require.ErrorContains(t, err, "namespace="+namespace)
					require.ErrorContains(t, err, "id="+stored.ID)
				})
			}
		})

		t.Run("CanonicalSharedRow", func(t *testing.T) {
			// Given a migrated canonical snapshot with its nullable legacy Rule relationship retained.
			legacy, err := legacyadapter.New(legacyadapter.Config{
				Client: client,
				Logger: testutils.NewDiscardLogger(t),
			})
			require.NoError(t, err)

			rule, err := legacy.CreateRule(t.Context(), notification.CreateRuleInput{
				NamespacedModel: models.NamespacedModel{Namespace: ulid.Make().String()},
				Name:            "historical invoice",
				Type:            notification.EventTypeInvoiceCreated,
				Config: notification.RuleConfig{
					RuleConfigMeta: notification.RuleConfigMeta{Type: notification.EventTypeInvoiceCreated},
					Invoice:        &notification.InvoiceRuleConfig{},
				},
			})
			require.NoError(t, err)

			payload := json.RawMessage(`{"id":"invoice-1","type":"standard","currency":"USD","metadata":{"producer_key":"kept"}}`)
			providerData := v4.ProviderDataCollection{"svix": {"message_id": "historical-message"}}
			stored, err := client.NotificationEvent.Create().
				SetNamespace(rule.Namespace).SetType(eventType.String()).SetRuleID(rule.ID).
				SetCreatedAt(time.Date(2026, time.December, 4, 15, 58, 53, 856755761, time.UTC)).
				SetPayload(payload).SetProviderData(providerData).Save(t.Context())
			require.NoError(t, err)

			// Reload because PostgreSQL stores microseconds while Ent's create result retains nanoseconds.
			stored, err = client.NotificationEvent.Get(t.Context(), stored.ID)
			require.NoError(t, err)

			// When either reader loads the shared row, then V4 preserves the snapshot without deriving current Rule state.
			actual, err := adapter.GetEvent(t.Context(), v4.GetEventInput{
				NamespacedID: models.NamespacedID{
					Namespace: stored.Namespace,
					ID:        stored.ID,
				},
			})
			require.NoError(t, err)
			require.JSONEq(t, string(payload), string(actual.Payload))
			require.Equal(t, stored.CreatedAt.UTC(), actual.CreatedAt)
			require.Equal(t, providerData, actual.ProviderData)
			require.Nil(t, actual.RuleSnapshot)

			compatible, err := legacy.GetEvent(t.Context(), notification.GetEventInput{
				Namespace: stored.Namespace,
				ID:        stored.ID,
			})
			require.NoError(t, err)
			require.Equal(t, stored.ID, compatible.ID)

			after, err := client.NotificationEvent.Get(t.Context(), stored.ID)
			require.NoError(t, err)
			require.JSONEq(t, string(payload), string(after.Payload))
			require.Equal(t, rule.ID, after.RuleID)
		})

		t.Run("SnapshotSurvivesRuleChanges", func(t *testing.T) {
			// Given an evaluated Rule, when it later changes and is deleted, then the Event retains its original snapshot.
			rule, err := adapter.CreateRule(t.Context(), v4.CreateRuleInput{
				Namespace: ulid.Make().String(),
				Name:      "original",
				EventType: eventType,
				Config:    json.RawMessage(`{"threshold":10}`),
			})
			require.NoError(t, err)

			snapshot := &v4.RuleSnapshot{
				NamespacedID:  rule.NamespacedID,
				Name:          rule.Name,
				EventType:     rule.EventType,
				Revision:      rule.Revision,
				Configuration: rule.Config,
			}
			created := createEvent(t, v4.CreateEventInput{
				Namespace:    rule.Namespace,
				EventType:    eventType,
				Payload:      json.RawMessage(`{}`),
				RuleSnapshot: snapshot,
			})
			_, err = transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.Rule, error) {
				return adapter.UpdateRule(ctx, v4.UpdateRuleInput{
					NamespacedID: rule.NamespacedID,
					Config:       new(json.RawMessage(`{"threshold":20}`)),
				})
			})
			require.NoError(t, err)
			require.NoError(t, transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
				return adapter.DeleteRule(ctx, v4.DeleteRuleInput{
					NamespacedID: rule.NamespacedID,
				})
			}))

			actual, err := adapter.GetEvent(t.Context(), v4.GetEventInput{
				NamespacedID: created.NamespacedID,
			})
			require.NoError(t, err)
			require.NotNil(t, actual.RuleSnapshot)
			require.Equal(t, snapshot.Name, actual.RuleSnapshot.Name)
			require.Equal(t, snapshot.Revision, actual.RuleSnapshot.Revision)
			require.JSONEq(t, string(snapshot.Configuration), string(actual.RuleSnapshot.Configuration))
		})

		t.Run("List", func(t *testing.T) {
			// Given tied creation timestamps, when paginated and filtered, then every matching Event appears once.
			now := time.Now().UTC().Truncate(time.Second)
			clock.FreezeTime(now)
			defer clock.UnFreeze()

			input := v4.CreateEventInput{
				Namespace: ulid.Make().String(),
				EventType: eventType,
				Payload:   json.RawMessage(`{}`),
			}
			ids := make([]string, 0, 3)
			for range 3 {
				ids = append(ids, createEvent(t, input).ID)
			}

			other := input
			other.EventType.Version = 2
			createEvent(t, other)
			other.Namespace = ulid.Make().String()
			other.EventType = eventType
			createEvent(t, other)

			query := v4.ListEventsInput{
				ListInput: v4.ListInput{
					Namespace: input.Namespace,
					Limit:     new(1),
				},
				EventType: &filter.FilterString{Eq: new(eventType.String())},
				CreatedAt: &filter.FilterTime{And: new([]filter.FilterTime{{Gte: new(now)}, {Lte: new(now)}})},
			}
			var actualIDs []string
			for range 4 {
				page, err := adapter.ListEvents(t.Context(), query)
				require.NoError(t, err)

				for _, event := range page.Items {
					actualIDs = append(actualIDs, event.ID)
				}

				if page.NextCursor == nil {
					break
				}

				query.Cursor = page.NextCursor
			}

			require.ElementsMatch(t, ids, actualIDs)

			query.Cursor = nil
			query.EventType = &filter.FilterString{Eq: new("v1.unknown.type")}
			page, err := adapter.ListEvents(t.Context(), query)
			require.NoError(t, err)
			require.Empty(t, page.Items)

			query.EventType = &filter.FilterString{}
			query.CreatedAt = &filter.FilterTime{Gt: new(now)}
			page, err = adapter.ListEvents(t.Context(), query)
			require.NoError(t, err)
			require.Empty(t, page.Items)
		})

		t.Run("OuterTransactionRollback", func(t *testing.T) {
			// Given a caller transaction, when subsequent work fails, then the Event rolls back.
			input := v4.CreateEventInput{
				Namespace: ulid.Make().String(),
				EventType: eventType,
				Payload:   json.RawMessage(`{}`),
			}
			failure := errors.New("later operation failed")
			err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
				if _, err := adapter.CreateEvent(ctx, input); err != nil {
					return err
				}

				return failure
			})
			require.ErrorIs(t, err, failure)

			count, err := client.NotificationEvent.Query().Where(eventdb.Namespace(input.Namespace)).Count(t.Context())
			require.NoError(t, err)
			require.Zero(t, count)
		})

		t.Run("Tracing", func(t *testing.T) {
			// Given a caller span, when every Event operation runs, then all three spans preserve it.
			ctx, parent := tracerProvider.Tracer("test").Start(t.Context(), "event-caller")
			defer parent.End()
			start := len(recorder.Ended())
			input := v4.CreateEventInput{
				Namespace: ulid.Make().String(),
				EventType: eventType,
				Payload:   json.RawMessage(`{}`),
			}
			created, err := transaction.Run(ctx, adapter, func(ctx context.Context) (*v4.Event, error) { return adapter.CreateEvent(ctx, input) })
			require.NoError(t, err)

			_, err = adapter.GetEvent(ctx, v4.GetEventInput{
				NamespacedID: created.NamespacedID,
			})
			require.NoError(t, err)

			_, err = adapter.ListEvents(ctx, v4.ListEventsInput{
				ListInput: v4.ListInput{
					Namespace: input.Namespace,
				},
			})
			require.NoError(t, err)
			spans := recorder.Ended()[start:]
			require.Len(t, spans, 3)

			var names []string
			for _, span := range spans {
				names = append(names, span.Name())
				require.Equal(t, parent.SpanContext().SpanID(), span.Parent().SpanID())
				require.Equal(t, codes.Ok, span.Status().Code)
			}

			require.ElementsMatch(t, []string{"notification.adapter.create_event", "notification.adapter.get_event", "notification.adapter.list_events"}, names)
		})

		t.Run("Cancellation", func(t *testing.T) {
			// Given a canceled caller, when operations reach PostgreSQL, then cancellation is preserved.
			input := v4.CreateEventInput{
				Namespace: ulid.Make().String(),
				EventType: eventType,
				Payload:   json.RawMessage(`{}`),
			}
			created := createEvent(t, input)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			_, err := adapter.CreateEvent(ctx, input)
			require.ErrorIs(t, err, context.Canceled)

			_, err = adapter.GetEvent(ctx, v4.GetEventInput{
				NamespacedID: created.NamespacedID,
			})
			require.ErrorIs(t, err, context.Canceled)

			_, err = adapter.ListEvents(ctx, v4.ListEventsInput{
				ListInput: v4.ListInput{
					Namespace: input.Namespace,
				},
			})
			require.ErrorIs(t, err, context.Canceled)
		})
	})

	t.Run("Channel", func(t *testing.T) {
		t.Run("Create", func(t *testing.T) {
			// Given a webhook Channel with configuration and user metadata.
			input := v4.CreateChannelAdapterInput{
				CreateChannelInput: v4.CreateChannelInput{
					Namespace:       ulid.Make().String(),
					ChannelType:     v4.ChannelTypeWebhook,
					Name:            "billing",
					Metadata:        models.Metadata{"team": "billing"},
					EventTypeFilter: v4.EventTypeFilter{"v1.billing.invoice.created", "v1.billing.invoice.updated"},
					Config: v4.WebhookConfig{
						URL:           "https://example.com/webhook",
						CustomHeaders: map[string]string{"X-Test": "original"},
						SigningSecret: "whsec_" + base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 32))),
					},
				},

				Generation:      1,
				ReconcileStatus: v4.ChannelReconcileStatusUnknown,
				ReconcileNextAt: time.Now().UTC(),
			}

			// When it is created through the adapter.
			result, err := adapter.CreateChannel(t.Context(), input)
			require.NoError(t, err)

			created := result.(*v4.WebhookChannel)
			identity := v4.GetChannelInput{
				NamespacedID: created.NamespacedID,
			}

			// Then desired state uses the V4 configuration encoding.
			require.NotEmpty(t, created.ID)
			require.Equal(t, input.Config, created.Config)
			require.Equal(t, input.EventTypeFilter, created.EventTypeFilter)
			require.Equal(t, input.Metadata, created.Metadata)

			stored, err := client.NotificationChannel.Get(t.Context(), created.ID)
			require.NoError(t, err)
			require.Equal(t, notification.ChannelTypeWebhook, stored.Type)

			configJSON, err := json.Marshal(created.Config)
			require.NoError(t, err)
			require.JSONEq(t, string(configJSON), string(stored.Config))

			t.Run("Get", func(t *testing.T) {
				// Given the stored Channel, when it is read, then its state is unchanged.
				actual, err := adapter.GetChannel(t.Context(), identity)
				require.NoError(t, err)
				require.Equal(t, created, actual)
			})

			t.Run("Update", func(t *testing.T) {
				// Given provider-owned state, independent of user configuration.
				providerData := v4.ProviderDataCollection{"svix": {"endpoint_id": "ep_test"}}
				annotations := models.Annotations{"test": true}
				_, err := client.NotificationChannel.UpdateOneID(created.ID).
					SetProviderData(providerData).SetAnnotations(annotations).Save(t.Context())
				require.NoError(t, err)

				t.Run("PreserveOmittedFields", func(t *testing.T) {
					// When only the name changes, then config and provider state survive.
					result, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (v4.ManagedChannel, error) {
						return adapter.UpdateChannel(ctx, v4.UpdateChannelAdapterInput{
							UpdateChannelInput: v4.UpdateChannelInput{
								NamespacedID: created.NamespacedID,
								Name:         new("renamed"),
							},
						})
					})
					require.NoError(t, err)

					updated := result.(*v4.WebhookChannel)
					require.Equal(t, "renamed", updated.Name)
					require.Equal(t, created.Config, updated.Config)
					require.Equal(t, providerData, updated.ProviderData)
					require.Equal(t, annotations, updated.Annotations)
					require.Equal(t, created.Metadata, updated.Metadata)
				})

				t.Run("ReplaceConfiguration", func(t *testing.T) {
					// When URL is supplied, then full config is saved with omitted headers preserved.
					result, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (v4.ManagedChannel, error) {
						return adapter.UpdateChannel(ctx, v4.UpdateChannelAdapterInput{
							UpdateChannelInput: v4.UpdateChannelInput{
								NamespacedID: created.NamespacedID,
								Config:       v4.WebhookConfigUpdate{URL: new("https://example.com/updated")},
							},
						})
					})
					require.NoError(t, err)

					updated := result.(*v4.WebhookChannel)
					require.Equal(t, "https://example.com/updated", updated.Config.URL)
					require.Equal(t, created.Config.CustomHeaders, updated.Config.CustomHeaders)
					require.Equal(t, providerData, updated.ProviderData)
				})

				t.Run("ClearHeaders", func(t *testing.T) {
					// Given the current config, when headers clear, then other attributes survive.
					before, err := adapter.GetChannel(t.Context(), identity)
					require.NoError(t, err)

					result, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (v4.ManagedChannel, error) {
						return adapter.UpdateChannel(ctx, v4.UpdateChannelAdapterInput{
							UpdateChannelInput: v4.UpdateChannelInput{
								NamespacedID: created.NamespacedID,
								Config:       v4.WebhookConfigUpdate{CustomHeaders: new(map[string]string(nil))},
							},
						})
					})
					require.NoError(t, err)

					updated := result.(*v4.WebhookChannel)
					require.Empty(t, updated.Config.CustomHeaders)
					require.Equal(t, before.(*v4.WebhookChannel).Config.URL, updated.Config.URL)
					require.Equal(t, before.(*v4.WebhookChannel).Config.SigningSecret, updated.Config.SigningSecret)
				})

				t.Run("ClearCollectionsAndDisable", func(t *testing.T) {
					// When empty collections and false/true values are explicit, then they replace stored values.
					result, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (v4.ManagedChannel, error) {
						return adapter.UpdateChannel(ctx, v4.UpdateChannelAdapterInput{
							UpdateChannelInput: v4.UpdateChannelInput{
								NamespacedID:    created.NamespacedID,
								Metadata:        new(models.Metadata{}),
								EventTypeFilter: new(v4.EventTypeFilter{}),
								Disabled:        new(true),
							},
						})
					})
					require.NoError(t, err)

					updated := result.(*v4.WebhookChannel)
					require.Empty(t, updated.Metadata)
					require.Empty(t, updated.EventTypeFilter)
					require.True(t, updated.Disabled)
				})

				t.Run("EmptyUpdate", func(t *testing.T) {
					// Given the current state, when no fields are supplied, then validation rejects the update without changing it.
					before, err := adapter.GetChannel(t.Context(), identity)
					require.NoError(t, err)

					after, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (v4.ManagedChannel, error) {
						return adapter.UpdateChannel(ctx, v4.UpdateChannelAdapterInput{
							UpdateChannelInput: v4.UpdateChannelInput{
								NamespacedID: created.NamespacedID,
								Config:       v4.WebhookConfigUpdate{},
							},
						})
					})
					require.ErrorAs(t, err, new(*models.GenericValidationError))
					require.Nil(t, after)

					stored, err := adapter.GetChannel(t.Context(), identity)
					require.NoError(t, err)
					require.Equal(t, before, stored)
				})
			})

			t.Run("Delete", func(t *testing.T) {
				// Given an existing Channel, when deleted, then identity and state remain readable.
				before, err := adapter.GetChannel(t.Context(), identity)
				require.NoError(t, err)
				require.NoError(t, transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
					return adapter.DeleteChannel(ctx, v4.DeleteChannelAdapterInput{
						DeleteChannelInput: identity,
						Generation:         2,
						ReconcileStatus:    v4.ChannelReconcileStatusUnknown,
						ReconcileNextAt:    time.Now().UTC(),
					})
				}))

				t.Run("GetDeleted", func(t *testing.T) {
					result, err := adapter.GetChannel(t.Context(), identity)
					require.NoError(t, err)

					deleted := result.(*v4.WebhookChannel)
					require.NotNil(t, deleted.DeletedAt)
					require.Equal(t, before.(*v4.WebhookChannel).Config, deleted.Config)
					require.Equal(t, before.(*v4.WebhookChannel).ProviderData, deleted.ProviderData)
				})

				t.Run("DeleteAgain", func(t *testing.T) {
					// When deletion repeats, then even the deletion timestamp stays unchanged.
					before, err := adapter.GetChannel(t.Context(), identity)
					require.NoError(t, err)
					require.NoError(t, transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
						return adapter.DeleteChannel(ctx, v4.DeleteChannelAdapterInput{
							DeleteChannelInput: identity,
							Generation:         2,
							ReconcileStatus:    v4.ChannelReconcileStatusUnknown,
							ReconcileNextAt:    time.Now().UTC(),
						})
					}))

					after, err := adapter.GetChannel(t.Context(), identity)
					require.NoError(t, err)
					require.Equal(t, before, after)
				})
			})

			t.Run("NamespaceIsolation", func(t *testing.T) {
				// Given another namespace, when addressing this ID, then every operation reports absence.
				other := models.NamespacedID{
					Namespace: ulid.Make().String(),
					ID:        created.ID,
				}
				_, err := adapter.GetChannel(t.Context(), v4.GetChannelInput{
					NamespacedID: other,
				})
				require.ErrorAs(t, err, new(*models.GenericNotFoundError))

				_, err = transaction.Run(t.Context(), adapter, func(ctx context.Context) (v4.ManagedChannel, error) {
					return adapter.UpdateChannel(ctx, v4.UpdateChannelAdapterInput{
						UpdateChannelInput: v4.UpdateChannelInput{
							NamespacedID: other,
							Name:         new("wrong"),
						},
					})
				})
				require.ErrorAs(t, err, new(*models.GenericNotFoundError))

				err = transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
					return adapter.DeleteChannel(ctx, v4.DeleteChannelAdapterInput{
						DeleteChannelInput: v4.DeleteChannelInput{
							NamespacedID: other,
						},

						Generation:      1,
						ReconcileStatus: v4.ChannelReconcileStatusUnknown,
						ReconcileNextAt: time.Now().UTC(),
					})
				})
				require.ErrorAs(t, err, new(*models.GenericNotFoundError))
			})
		})

		t.Run("List", func(t *testing.T) {
			// Given active, disabled, deleted and foreign-namespace Channels.
			namespace := ulid.Make().String()

			clock.FreezeTime(time.Now().UTC().Truncate(time.Second))
			defer clock.UnFreeze()

			var channels []*v4.WebhookChannel
			for i := range 4 {
				input := v4.CreateChannelAdapterInput{
					CreateChannelInput: v4.CreateChannelInput{
						Namespace:   namespace,
						ChannelType: v4.ChannelTypeWebhook,
						Name:        "list",
						Disabled:    i == 1,
						Config:      v4.WebhookConfig{URL: "https://example.com"},
					},

					Generation:      1,
					ReconcileStatus: v4.ChannelReconcileStatusUnknown,
					ReconcileNextAt: time.Now().UTC(),
				}
				if i == 3 {
					input.Namespace = ulid.Make().String()
				}

				result, err := adapter.CreateChannel(t.Context(), input)
				require.NoError(t, err)

				channels = append(channels, result.(*v4.WebhookChannel))
			}

			require.NoError(t, transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
				return adapter.DeleteChannel(ctx, v4.DeleteChannelAdapterInput{
					DeleteChannelInput: v4.DeleteChannelInput{
						NamespacedID: channels[2].NamespacedID,
					},

					Generation:      1,
					ReconcileStatus: v4.ChannelReconcileStatusUnknown,
					ReconcileNextAt: time.Now().UTC(),
				})
			}))

			t.Run("Filters", func(t *testing.T) {
				// When filters combine, then they use V4 type spelling and include only matching namespace rows.
				result, err := adapter.ListChannels(t.Context(), v4.ListChannelsInput{
					ListInput: v4.ListInput{
						Namespace: namespace,
					},
					ChannelType: &filter.FilterString{And: new([]filter.FilterString{
						{Like: new("web%")}, {Ne: new("unknown")},
					})},
					Disabled: &filter.FilterBoolean{Eq: new(false)},
					Deleted:  &filter.FilterBoolean{Eq: new(false)},
				})
				require.NoError(t, err)
				require.Len(t, result.Items, 1)
				require.Equal(t, channels[0].ID, result.Items[0].(*v4.WebhookChannel).ID)

				deleted, err := adapter.ListChannels(t.Context(), v4.ListChannelsInput{
					ListInput: v4.ListInput{
						Namespace: namespace,
					},
					Deleted: &filter.FilterBoolean{Eq: new(true)},
				})
				require.NoError(t, err)
				require.Len(t, deleted.Items, 1)
				require.Equal(t, channels[2].ID, deleted.Items[0].(*v4.WebhookChannel).ID)

				unknown, err := adapter.ListChannels(t.Context(), v4.ListChannelsInput{
					ListInput: v4.ListInput{
						Namespace: namespace,
					},
					ChannelType: &filter.FilterString{Eq: new("WEBHOOK")},
				})
				require.NoError(t, err)
				require.Empty(t, unknown.Items)
			})

			t.Run("Pagination", func(t *testing.T) {
				// Given equal creation timestamps, when paging, then ID breaks ties without duplicates.
				input := v4.ListChannelsInput{
					ListInput: v4.ListInput{
						Namespace: namespace,
						Limit:     new(1),
					},
				}
				seen := make(map[string]bool)
				for range 4 {
					page, err := adapter.ListChannels(t.Context(), input)
					require.NoError(t, err)

					if len(page.Items) == 0 {
						require.Nil(t, page.NextCursor)

						break
					}

					require.Len(t, page.Items, 1)

					id := page.Items[0].(*v4.WebhookChannel).ID
					require.False(t, seen[id])

					seen[id] = true
					require.NotNil(t, page.NextCursor)

					input.Cursor = page.NextCursor
				}

				require.Len(t, seen, 3)
			})
		})

		t.Run("TransactionRollback", func(t *testing.T) {
			// Given an outer service transaction, when it fails, then adapter writes roll back with it.
			rollbackErr := errors.New("rollback service operation")
			var identity v4.GetChannelInput
			err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
				result, err := adapter.CreateChannel(ctx, v4.CreateChannelAdapterInput{
					CreateChannelInput: v4.CreateChannelInput{
						Namespace:   ulid.Make().String(),
						ChannelType: v4.ChannelTypeWebhook,
						Name:        "rollback",
						Config:      v4.WebhookConfig{URL: "https://example.com"},
					},

					Generation:      1,
					ReconcileStatus: v4.ChannelReconcileStatusUnknown,
					ReconcileNextAt: time.Now().UTC(),
				})
				require.NoError(t, err)

				identity.NamespacedID = result.(*v4.WebhookChannel).NamespacedID
				_, err = adapter.GetChannel(ctx, identity)
				require.NoError(t, err)

				return rollbackErr
			})
			require.ErrorIs(t, err, rollbackErr)

			_, err = adapter.GetChannel(t.Context(), identity)
			require.ErrorAs(t, err, new(*models.GenericNotFoundError))
		})

		t.Run("ConcurrentConfigurationUpdates", func(t *testing.T) {
			// Given a transaction holding the Channel lock after changing its URL.
			result, err := adapter.CreateChannel(t.Context(), v4.CreateChannelAdapterInput{
				CreateChannelInput: v4.CreateChannelInput{
					Namespace:   ulid.Make().String(),
					ChannelType: v4.ChannelTypeWebhook,
					Name:        "concurrent",
					Config:      v4.WebhookConfig{URL: "https://example.com"},
				},

				Generation:      1,
				ReconcileStatus: v4.ChannelReconcileStatusUnknown,
				ReconcileNextAt: time.Now().UTC(),
			})
			require.NoError(t, err)

			channel := result.(*v4.WebhookChannel)

			competingCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			backend := make(chan int, 1)
			results := make(chan v4.ManagedChannel, 1)
			failures := make(chan error, 1)

			err = transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
				_, err := transaction.Run(ctx, adapter, func(ctx context.Context) (v4.ManagedChannel, error) {
					return adapter.UpdateChannel(ctx, v4.UpdateChannelAdapterInput{
						UpdateChannelInput: v4.UpdateChannelInput{
							NamespacedID: channel.NamespacedID,
							Config:       v4.WebhookConfigUpdate{URL: new("https://example.com/locked")},
						},
					})
				})
				require.NoError(t, err)

				// When a contender starts, observe its blocked SELECT before committing.
				go func() {
					value, err := transaction.Run(competingCtx, adapter, func(ctx context.Context) (v4.ManagedChannel, error) {
						driver, err := transaction.GetDriverFromContext(ctx)
						if err != nil {
							return nil, err
						}

						tx := driver.(*entutils.TxDriver)
						conn := entdb.NewTxClientFromRawConfig(ctx, *tx.GetConfig()).Client()
						rows, err := conn.QueryContext(ctx, "SELECT pg_backend_pid()")
						if err != nil {
							return nil, err
						}

						var pid int
						if !rows.Next() {
							_ = rows.Close()

							return nil, errors.New("missing backend pid")
						}

						err = rows.Scan(&pid)
						_ = rows.Close()
						if err != nil {
							return nil, err
						}

						backend <- pid

						return adapter.UpdateChannel(ctx, v4.UpdateChannelAdapterInput{
							UpdateChannelInput: v4.UpdateChannelInput{
								NamespacedID: channel.NamespacedID,
								Config:       v4.WebhookConfigUpdate{CustomHeaders: new(map[string]string{"X-Concurrent": "yes"})},
							},
						})
					})
					results <- value
					failures <- err
				}()
				var pid int
				select {
				case pid = <-backend:
				case err := <-failures:
					return err
				case <-competingCtx.Done():
					return competingCtx.Err()
				}

				if !assert.Eventually(t, func() bool {
					var waiting bool
					err := testDB.EntDriver.Driver().DB().QueryRowContext(competingCtx,
						"SELECT wait_event_type = 'Lock' AND query LIKE 'SELECT%FOR UPDATE%' FROM pg_stat_activity WHERE pid = $1", pid).Scan(&waiting)

					return err == nil && waiting
				}, 5*time.Second, 10*time.Millisecond) {
					return errors.New("competing update did not block before reading channel configuration")
				}

				return nil
			})
			require.NoError(t, err)

			// Then the same contender resumes and merges the first writer's committed URL.
			result = <-results
			require.NoError(t, <-failures)

			updated := result.(*v4.WebhookChannel)
			require.Equal(t, "https://example.com/locked", updated.Config.URL)
			require.Equal(t, map[string]string{"X-Concurrent": "yes"}, updated.Config.CustomHeaders)
		})
	})

	t.Run("Rule", func(t *testing.T) {
		t.Run("Create", func(t *testing.T) {
			// Given a domain-defined event type and opaque configuration.
			input := v4.CreateRuleInput{
				Namespace: ulid.Make().String(),
				Name:      "threshold",
				EventType: v4.EventType{
					Name:    "custom.balance.triggered",
					Version: 3,
				},
				Config:   json.RawMessage(`{"threshold":42,"features":["requests"]}`),
				Metadata: models.Metadata{"owner": "billing"},
			}

			// When created, then it has revision 1 and no Channel assignments.
			created, err := adapter.CreateRule(t.Context(), input)
			require.NoError(t, err)
			require.EqualValues(t, 1, created.Revision)
			require.Equal(t, input.EventType, created.EventType)
			require.JSONEq(t, string(input.Config), string(created.Config))
			require.Equal(t, input.Metadata, created.Metadata)

			stored, err := client.NotificationRule.Query().Where(notificationrule.ID(created.ID)).Only(t.Context())
			require.NoError(t, err)
			require.Equal(t, input.EventType.String(), stored.Type)

			identity := v4.GetRuleInput{
				NamespacedID: created.NamespacedID,
			}

			t.Run("Get", func(t *testing.T) {
				actual, err := adapter.GetRule(t.Context(), identity)
				require.NoError(t, err)
				require.JSONEq(t, string(created.Config), string(actual.Config))

				// JSONB normalizes formatting; all other fields must round-trip exactly.
				expected := *created
				expected.Config = actual.Config
				require.Equal(t, &expected, actual)
			})

			t.Run("Update", func(t *testing.T) {
				t.Run("PreserveOmittedFields", func(t *testing.T) {
					// Given stored annotations, when only the name changes, then config and annotations survive.
					annotations := models.Annotations{"test": true}
					require.NoError(t, client.NotificationRule.UpdateOneID(created.ID).SetAnnotations(annotations).Exec(t.Context()))

					before, err := adapter.GetRule(t.Context(), identity)
					require.NoError(t, err)

					updated, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.Rule, error) {
						return adapter.UpdateRule(ctx, v4.UpdateRuleInput{
							NamespacedID: created.NamespacedID,
							Name:         new("renamed"),
						})
					})
					require.NoError(t, err)
					require.Equal(t, before.Revision+1, updated.Revision)
					require.Equal(t, "renamed", updated.Name)
					require.Equal(t, before.EventType, updated.EventType)
					require.JSONEq(t, string(before.Config), string(updated.Config))
					require.Equal(t, annotations, updated.Annotations)
					require.Equal(t, before.Metadata, updated.Metadata)
				})

				t.Run("ReplaceConfigurationAndClearMetadata", func(t *testing.T) {
					// When supplied config replaces the previous object, then omitted JSON keys disappear.
					before, err := adapter.GetRule(t.Context(), identity)
					require.NoError(t, err)

					updated, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.Rule, error) {
						return adapter.UpdateRule(ctx, v4.UpdateRuleInput{
							NamespacedID: created.NamespacedID,
							Config:       new(json.RawMessage(`{"threshold":9}`)),
							Metadata:     new(models.Metadata{}),
							Disabled:     new(false),
						})
					})
					require.NoError(t, err)
					require.Equal(t, before.Revision+1, updated.Revision)
					require.JSONEq(t, `{"threshold":9}`, string(updated.Config))
					require.Empty(t, updated.Metadata)
					require.False(t, updated.Disabled)
				})

				t.Run("RejectEmptyUpdate", func(t *testing.T) {
					// When no fields are supplied, then validation rejects the request without advancing revision.
					before, err := adapter.GetRule(t.Context(), identity)
					require.NoError(t, err)

					result, err := adapter.UpdateRule(t.Context(), v4.UpdateRuleInput{
						NamespacedID: created.NamespacedID,
					})
					require.ErrorAs(t, err, new(*models.GenericValidationError))
					require.Nil(t, result)

					after, err := adapter.GetRule(t.Context(), identity)
					require.NoError(t, err)
					require.Equal(t, before, after)
				})
			})

			t.Run("NamespaceIsolation", func(t *testing.T) {
				// Given another namespace, when accessing this ID, then each operation reports absence.
				other := models.NamespacedID{
					Namespace: ulid.Make().String(),
					ID:        created.ID,
				}
				_, err := adapter.GetRule(t.Context(), v4.GetRuleInput{
					NamespacedID: other,
				})
				require.ErrorAs(t, err, new(*models.GenericNotFoundError))

				_, err = transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.Rule, error) {
					return adapter.UpdateRule(ctx, v4.UpdateRuleInput{
						NamespacedID: other,
						Name:         new("wrong"),
					})
				})
				require.ErrorAs(t, err, new(*models.GenericNotFoundError))

				err = transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
					return adapter.DeleteRule(ctx, v4.DeleteRuleInput{
						NamespacedID: other,
					})
				})
				require.ErrorAs(t, err, new(*models.GenericNotFoundError))
			})

			t.Run("Delete", func(t *testing.T) {
				// When deleted, then config and revision remain available and deletion is idempotent.
				before, err := adapter.GetRule(t.Context(), identity)
				require.NoError(t, err)
				require.NoError(t, transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
					return adapter.DeleteRule(ctx, identity)
				}))

				deleted, err := adapter.GetRule(t.Context(), identity)
				require.NoError(t, err)
				require.NotNil(t, deleted.DeletedAt)
				require.Equal(t, before.Revision, deleted.Revision)
				require.Equal(t, before.Config, deleted.Config)

				t.Run("DeleteAgain", func(t *testing.T) {
					require.NoError(t, transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
						return adapter.DeleteRule(ctx, identity)
					}))

					again, err := adapter.GetRule(t.Context(), identity)
					require.NoError(t, err)
					require.Equal(t, deleted, again)
				})
			})
		})

		t.Run("List", func(t *testing.T) {
			// Given same-time Rules across event versions, states and namespaces.
			clock.FreezeTime(time.Now().UTC().Truncate(time.Second))
			defer clock.UnFreeze()

			namespace := ulid.Make().String()
			var rules []*v4.Rule
			for i := range 4 {
				input := v4.CreateRuleInput{
					Namespace: namespace,
					Name:      "list",
					EventType: v4.EventType{
						Name:    "balance.triggered",
						Version: 1,
					},
					Config:   json.RawMessage(`{}`),
					Disabled: i == 1,
				}

				if i == 2 {
					input.EventType.Version = 2
				}

				if i == 3 {
					input.Namespace = ulid.Make().String()
				}

				rule, err := adapter.CreateRule(t.Context(), input)
				require.NoError(t, err)

				rules = append(rules, rule)
			}

			require.NoError(t, transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
				return adapter.DeleteRule(ctx, v4.DeleteRuleInput{
					NamespacedID: rules[2].NamespacedID,
				})
			}))

			t.Run("Filters", func(t *testing.T) {
				// When version, disabled and deleted filters combine, then only matching rows are returned.
				result, err := adapter.ListRules(t.Context(), v4.ListRulesInput{
					ListInput: v4.ListInput{
						Namespace: namespace,
					},
					EventType: &filter.FilterString{And: new([]filter.FilterString{
						{Eq: new("v1.balance.triggered")}, {In: &[]string{"v1.balance.triggered", "v1.invoice.created"}},
					})},
					Disabled: &filter.FilterBoolean{Eq: new(false)},
					Deleted:  &filter.FilterBoolean{Eq: new(false)},
				})
				require.NoError(t, err)
				require.Len(t, result.Items, 1)
				require.Equal(t, rules[0].ID, result.Items[0].ID)

				deleted, err := adapter.ListRules(t.Context(), v4.ListRulesInput{
					ListInput: v4.ListInput{
						Namespace: namespace,
					},
					Deleted: &filter.FilterBoolean{Eq: new(true)},
				})
				require.NoError(t, err)
				require.Len(t, deleted.Items, 1)
				require.Equal(t, rules[2].ID, deleted.Items[0].ID)

				unknown, err := adapter.ListRules(t.Context(), v4.ListRulesInput{
					ListInput: v4.ListInput{
						Namespace: namespace,
					},
					EventType: &filter.FilterString{Eq: new("v99.other.event")},
				})
				require.NoError(t, err)
				require.Empty(t, unknown.Items)
			})

			t.Run("Pagination", func(t *testing.T) {
				// When paging tied timestamps, then ID ordering gives every Rule once, including deleted Rules.
				input := v4.ListRulesInput{
					ListInput: v4.ListInput{
						Namespace: namespace,
						Limit:     new(1),
					},
				}
				seen := make(map[string]bool)
				for range 4 {
					page, err := adapter.ListRules(t.Context(), input)
					require.NoError(t, err)

					if len(page.Items) == 0 {
						require.Nil(t, page.NextCursor)

						break
					}

					require.Len(t, page.Items, 1)
					require.False(t, seen[page.Items[0].ID])

					seen[page.Items[0].ID] = true
					require.NotNil(t, page.NextCursor)

					input.Cursor = page.NextCursor
				}

				require.Len(t, seen, 3)
			})
		})

		t.Run("TransactionRollback", func(t *testing.T) {
			// Given an existing Rule, when the service rolls back, then configuration and revision both revert.
			created, err := adapter.CreateRule(t.Context(), v4.CreateRuleInput{
				Namespace: ulid.Make().String(),
				Name:      "rollback",
				EventType: v4.EventType{
					Name:    "balance.triggered",
					Version: 1,
				},
				Config: json.RawMessage(`{}`),
			})
			require.NoError(t, err)

			rollbackErr := errors.New("rollback rule update")
			err = transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
				updated, err := adapter.UpdateRule(ctx, v4.UpdateRuleInput{
					NamespacedID: created.NamespacedID,
					Config:       new(json.RawMessage(`{"new":true}`)),
				})
				require.NoError(t, err)
				require.EqualValues(t, 2, updated.Revision)

				return rollbackErr
			})
			require.ErrorIs(t, err, rollbackErr)

			stored, err := adapter.GetRule(t.Context(), v4.GetRuleInput{
				NamespacedID: created.NamespacedID,
			})
			require.NoError(t, err)
			require.Equal(t, created, stored)
		})

		t.Run("ConcurrentUpdates", func(t *testing.T) {
			// Given an uncommitted update, when another updater arrives, then its row read waits.
			created, err := adapter.CreateRule(t.Context(), v4.CreateRuleInput{
				Namespace: ulid.Make().String(),
				Name:      "concurrent",
				EventType: v4.EventType{
					Name:    "balance.triggered",
					Version: 1,
				},
				Config: json.RawMessage(`{}`),
			})
			require.NoError(t, err)

			err = transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
				updated, err := adapter.UpdateRule(ctx, v4.UpdateRuleInput{
					NamespacedID: created.NamespacedID,
					Name:         new("locked"),
				})
				require.NoError(t, err)
				require.EqualValues(t, 2, updated.Revision)

				competing, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
				defer cancel()
				_, err = transaction.Run(competing, adapter, func(ctx context.Context) (*v4.Rule, error) {
					return adapter.UpdateRule(ctx, v4.UpdateRuleInput{
						NamespacedID: created.NamespacedID,
						Disabled:     new(true),
					})
				})
				require.Error(t, err)
				require.ErrorIs(t, competing.Err(), context.DeadlineExceeded)

				return nil
			})
			require.NoError(t, err)

			// When retried after commit, then the next revision retains the first writer's changes.
			updated, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.Rule, error) {
				return adapter.UpdateRule(ctx, v4.UpdateRuleInput{
					NamespacedID: created.NamespacedID,
					Disabled:     new(true),
				})
			})
			require.NoError(t, err)
			require.EqualValues(t, 3, updated.Revision)
			require.Equal(t, "locked", updated.Name)
			require.True(t, updated.Disabled)
		})

		t.Run("RevisionLimit", func(t *testing.T) {
			type test struct {
				name    string
				initial int
			}

			cases := []test{
				{
					name:    "2147483646",
					initial: math.MaxInt32 - 1,
				},
				{
					name:    "2147483647",
					initial: math.MaxInt32,
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					// given: a Rule at the final valid revisions
					created, err := adapter.CreateRule(t.Context(), v4.CreateRuleInput{
						Namespace: ulid.Make().String(),
						Name:      "limit",
						EventType: v4.EventType{
							Name:    "invoice.created",
							Version: 1,
						},
						Config: json.RawMessage(`{}`),
					})
					require.NoError(t, err)

					err = client.NotificationRule.UpdateOneID(created.ID).SetRevision(tc.initial).Exec(t.Context())
					require.NoError(t, err)

					// when: an update tries to advance the revision
					_, err = transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.Rule, error) {
						return adapter.UpdateRule(ctx, v4.UpdateRuleInput{
							NamespacedID: created.NamespacedID,
							Name:         new("updated"),
						})
					})
					if tc.initial == math.MaxInt32 {
						require.Error(t, err)
					} else {
						require.NoError(t, err)
					}

					// then: overflow preserves the Rule and the final valid increment succeeds
					stored, err := adapter.GetRule(t.Context(), v4.GetRuleInput{
						NamespacedID: created.NamespacedID,
					})
					require.NoError(t, err)

					require.Equal(t, math.MaxInt32, stored.Revision)

					if tc.initial == math.MaxInt32 {
						require.Equal(t, created.Name, stored.Name)
					} else {
						require.Equal(t, "updated", stored.Name)
					}
				})
			}
		})

		t.Run("FeatureReferenceCompatibility", func(t *testing.T) {
			legacy, err := legacyadapter.New(legacyadapter.Config{
				Client: client,
				Logger: testutils.NewDiscardLogger(t),
			})
			require.NoError(t, err)

			featureID := ulid.Make().String()
			type test struct {
				name      string
				eventType v4.EventType
				config    json.RawMessage
				want      notification.RuleConfig
			}

			cases := []test{
				{
					name: "entitlement.usage_period.reset",
					eventType: v4.EventType{
						Name:    "entitlement.usage_period.reset",
						Version: 1,
					},
					config: json.RawMessage(fmt.Sprintf(`{"features":[{"id":%q}]}`, featureID)),
					want: notification.RuleConfig{
						RuleConfigMeta: notification.RuleConfigMeta{
							Type: notification.EventTypeEntitlementReset,
						},
						EntitlementReset: &notification.EntitlementResetRuleConfig{
							Features: []string{featureID},
						},
					},
				},
				{
					name: "entitlement.balance_threshold.triggered",
					eventType: v4.EventType{
						Name:    "entitlement.balance_threshold.triggered",
						Version: 1,
					},
					config: json.RawMessage(fmt.Sprintf(`{"features":[{"id":%q}],"thresholds":[{"type":"usage_percentage","value":50}]}`, featureID)),
					want: notification.RuleConfig{
						RuleConfigMeta: notification.RuleConfigMeta{
							Type: notification.EventTypeBalanceThreshold,
						},
						BalanceThreshold: &notification.BalanceThresholdRuleConfig{
							Features: []string{featureID},
							Thresholds: []notification.BalanceThreshold{
								{
									Type:  notification.BalanceThresholdTypeUsagePercentage,
									Value: 50,
								},
							},
						},
					},
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					// Given feature-reference objects written through V4 into the shared table.
					created, err := adapter.CreateRule(t.Context(), v4.CreateRuleInput{
						Namespace: ulid.Make().String(),
						Name:      "feature references",
						EventType: tc.eventType,
						Config:    tc.config,
					})
					require.NoError(t, err)

					// When V1 reads the Rule, then it exposes IDs without rewriting the stored objects.
					legacyInput := notification.GetRuleInput{
						Namespace: created.Namespace,
						ID:        created.ID,
					}
					actual, err := legacy.GetRule(t.Context(), legacyInput)
					require.NoError(t, err)
					require.Equal(t, tc.want, actual.Config)

					stored, err := client.NotificationRule.Get(t.Context(), created.ID)
					require.NoError(t, err)
					require.JSONEq(t, string(tc.config), string(stored.Config))

					t.Run("Update", func(t *testing.T) {
						// When V4 writes a replacement object config, then V1 still returns its ID-based representation.
						updated, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.Rule, error) {
							return adapter.UpdateRule(ctx, v4.UpdateRuleInput{
								NamespacedID: created.NamespacedID,
								Name:         new("updated feature references"),
								Config:       new(tc.config),
							})
						})
						require.NoError(t, err)
						require.Equal(t, 2, updated.Revision)

						actual, err := legacy.GetRule(t.Context(), legacyInput)
						require.NoError(t, err)
						require.Equal(t, updated.Name, actual.Name)
						require.Equal(t, tc.want, actual.Config)

						current, err := adapter.GetRule(t.Context(), v4.GetRuleInput{
							NamespacedID: created.NamespacedID,
						})
						require.NoError(t, err)
						require.JSONEq(t, string(tc.config), string(current.Config))
					})
				})
			}
		})

		t.Run("SharedPersistence", func(t *testing.T) {
			legacy, err := legacyadapter.New(legacyadapter.Config{
				Client: client,
				Logger: testutils.NewDiscardLogger(t),
			})
			require.NoError(t, err)

			featureID := ulid.Make().String()

			// V1 writes canonical feature-reference objects. V4 persistence must
			// preserve these configs without interpreting them.
			type test struct {
				name   string
				config notification.RuleConfig
				stored string
			}

			cases := []test{
				{
					name: string(notification.EventTypeBalanceThreshold),
					config: notification.RuleConfig{
						RuleConfigMeta: notification.RuleConfigMeta{
							Type: notification.EventTypeBalanceThreshold,
						},
						BalanceThreshold: &notification.BalanceThresholdRuleConfig{
							Features: []string{featureID},
							Thresholds: []notification.BalanceThreshold{
								{
									Type:  notification.BalanceThresholdTypeUsagePercentage,
									Value: 50,
								},
							},
						},
					},
					stored: fmt.Sprintf(`{"features":[{"id":%q}],"thresholds":[{"type":"usage_percentage","value":50}]}`, featureID),
				},
				{
					name: string(notification.EventTypeEntitlementReset),
					config: notification.RuleConfig{
						RuleConfigMeta: notification.RuleConfigMeta{
							Type: notification.EventTypeEntitlementReset,
						},
						EntitlementReset: &notification.EntitlementResetRuleConfig{
							Features: []string{featureID},
						},
					},
					stored: fmt.Sprintf(`{"features":[{"id":%q}]}`, featureID),
				},
				{
					name: string(notification.EventTypeInvoiceCreated),
					config: notification.RuleConfig{
						RuleConfigMeta: notification.RuleConfigMeta{
							Type: notification.EventTypeInvoiceCreated,
						},
						Invoice: &notification.InvoiceRuleConfig{},
					},
					stored: `{}`,
				},
				{
					name: string(notification.EventTypeInvoiceUpdated),
					config: notification.RuleConfig{
						RuleConfigMeta: notification.RuleConfigMeta{
							Type: notification.EventTypeInvoiceUpdated,
						},
						Invoice: &notification.InvoiceRuleConfig{},
					},
					stored: `{}`,
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					// Given a Rule created by V1, when V4 reads it, then identity, config and revision are shared.
					created, err := legacy.CreateRule(t.Context(), notification.CreateRuleInput{
						NamespacedModel: models.NamespacedModel{Namespace: ulid.Make().String()},
						Name:            "legacy",
						Type:            tc.config.Type,
						Config:          tc.config,
					})
					require.NoError(t, err)

					stored, err := client.NotificationRule.Get(t.Context(), created.ID)
					require.NoError(t, err)
					require.JSONEq(t, tc.stored, string(stored.Config))

					eventType, err := v4.ParseEventType(stored.Type)
					require.NoError(t, err)

					identity := v4.GetRuleInput{
						NamespacedID: created.NamespacedID,
					}
					shared, err := adapter.GetRule(t.Context(), identity)
					require.NoError(t, err)
					require.Equal(t, created.NamespacedID, shared.NamespacedID)
					require.Equal(t, eventType, shared.EventType)
					require.Equal(t, 1, shared.Revision)
					require.JSONEq(t, tc.stored, string(shared.Config))

					// When V4 creates a Rule of the same known type, then V1 can read it too.
					current, err := adapter.CreateRule(t.Context(), v4.CreateRuleInput{
						Namespace: created.Namespace,
						Name:      "current",
						EventType: eventType,
						Config:    json.RawMessage(tc.stored),
					})
					require.NoError(t, err)

					fetched, err := legacy.GetRule(t.Context(), notification.GetRuleInput{
						Namespace: current.Namespace,
						ID:        current.ID,
					})
					require.NoError(t, err)
					require.Equal(t, current.NamespacedID, fetched.NamespacedID)
					require.Equal(t, tc.config, fetched.Config)
					require.Empty(t, fetched.Channels)

					// Then filtered lists from both adapters include both writers' rows.
					legacyRules, err := legacy.ListRules(t.Context(), notification.ListRulesInput{
						Namespace:       created.Namespace,
						IncludeDisabled: true,
						Type:            &filter.FilterString{Eq: new(string(tc.config.Type))},
					})
					require.NoError(t, err)
					require.Len(t, legacyRules.Items, 2)
					require.ElementsMatch(t, []string{created.ID, current.ID}, []string{legacyRules.Items[0].ID, legacyRules.Items[1].ID})

					currentRules, err := adapter.ListRules(t.Context(), v4.ListRulesInput{
						ListInput: v4.ListInput{
							Namespace: created.Namespace,
						},
						EventType: &filter.FilterString{Eq: new(eventType.String())},
					})
					require.NoError(t, err)
					require.Len(t, currentRules.Items, 2)
					require.ElementsMatch(t, []string{created.ID, current.ID}, []string{currentRules.Items[0].ID, currentRules.Items[1].ID})

					t.Run("InterleavedUpdates", func(t *testing.T) {
						// When V1 and V4 update the same row, then each writer advances the shared revision once.
						_, err := legacy.UpdateRule(t.Context(), notification.UpdateRuleInput{
							NamespacedID: created.NamespacedID,
							Name:         "legacy updated",
							Config:       tc.config,
							Disabled:     true,
						})
						require.NoError(t, err)

						before, err := adapter.GetRule(t.Context(), identity)
						require.NoError(t, err)
						require.Equal(t, 2, before.Revision)
						require.True(t, before.Disabled)

						updated, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.Rule, error) {
							return adapter.UpdateRule(ctx, v4.UpdateRuleInput{
								NamespacedID: created.NamespacedID,
								Name:         new("v4 updated"),
								Config:       new(json.RawMessage(tc.stored)),
								Disabled:     new(false),
							})
						})
						require.NoError(t, err)
						require.Equal(t, 3, updated.Revision)
						require.Equal(t, eventType, updated.EventType)

						actual, err := legacy.GetRule(t.Context(), notification.GetRuleInput{
							Namespace: created.Namespace,
							ID:        created.ID,
						})
						require.NoError(t, err)
						require.Equal(t, "v4 updated", actual.Name)
						require.Equal(t, tc.config, actual.Config)
						require.False(t, actual.Disabled)
					})

					t.Run("DeletedReads", func(t *testing.T) {
						// When V4 soft-deletes a shared Rule, then both readers return its deletion timestamp and config.
						before, err := adapter.GetRule(t.Context(), identity)
						require.NoError(t, err)

						err = transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
							return adapter.DeleteRule(ctx, identity)
						})
						require.NoError(t, err)

						deleted, err := adapter.GetRule(t.Context(), identity)
						require.NoError(t, err)
						require.NotNil(t, deleted.DeletedAt)
						require.Equal(t, before.Revision, deleted.Revision)
						require.JSONEq(t, string(before.Config), string(deleted.Config))

						actual, err := legacy.GetRule(t.Context(), notification.GetRuleInput{
							Namespace: created.Namespace,
							ID:        created.ID,
						})
						require.NoError(t, err)
						require.Equal(t, deleted.DeletedAt, actual.DeletedAt)
						require.Equal(t, tc.config, actual.Config)
					})
				})
			}
		})

		t.Run("Tracing", func(t *testing.T) {
			// Given a caller span, when the lifecycle runs, then every Rule operation is traced.
			ctx, parent := tracerProvider.Tracer("test").Start(t.Context(), "rule caller")
			defer parent.End()
			start := len(recorder.Ended())
			created, err := adapter.CreateRule(ctx, v4.CreateRuleInput{
				Namespace: ulid.Make().String(),
				Name:      "tracing",
				EventType: v4.EventType{
					Name:    "balance.triggered",
					Version: 1,
				},
				Config: json.RawMessage(`{}`),
			})
			require.NoError(t, err)

			identity := v4.GetRuleInput{
				NamespacedID: created.NamespacedID,
			}
			_, err = adapter.GetRule(ctx, identity)
			require.NoError(t, err)

			_, err = transaction.Run(ctx, adapter, func(ctx context.Context) (*v4.Rule, error) {
				return adapter.UpdateRule(ctx, v4.UpdateRuleInput{
					NamespacedID: created.NamespacedID,
					Name:         new("traced"),
				})
			})
			require.NoError(t, err)

			_, err = adapter.ListRules(ctx, v4.ListRulesInput{
				ListInput: v4.ListInput{
					Namespace: created.Namespace,
				},
			})
			require.NoError(t, err)
			require.NoError(t, transaction.RunWithNoValue(ctx, adapter, func(ctx context.Context) error { return adapter.DeleteRule(ctx, identity) }))

			spans := recorder.Ended()[start:]
			require.Len(t, spans, 5)

			names := make(map[string]bool)
			for _, span := range spans {
				names[span.Name()] = true
				require.Equal(t, codes.Ok, span.Status().Code)
				require.Equal(t, parent.SpanContext().SpanID(), span.Parent().SpanID())
			}

			for _, name := range []string{"create_rule", "get_rule", "update_rule", "delete_rule", "list_rules"} {
				require.True(t, names["notification.adapter."+name])
			}
		})
	})

	t.Run("Tracing", func(t *testing.T) {
		// Given a fresh tracing scope, when each operation runs, then all spans
		// retain the caller's trace and report successful completion.
		ctx, parent := tracerProvider.Tracer("test").Start(t.Context(), "caller")
		defer parent.End()
		start := len(recorder.Ended())

		result, err := adapter.CreateChannel(ctx, v4.CreateChannelAdapterInput{
			CreateChannelInput: v4.CreateChannelInput{
				Namespace:   ulid.Make().String(),
				ChannelType: v4.ChannelTypeWebhook,
				Name:        "tracing",
				Config:      v4.WebhookConfig{URL: "https://example.com"},
			},

			Generation:      1,
			ReconcileStatus: v4.ChannelReconcileStatusUnknown,
			ReconcileNextAt: time.Now().UTC(),
		})
		require.NoError(t, err)

		channel := result.(*v4.WebhookChannel)
		identity := v4.GetChannelInput{
			NamespacedID: channel.NamespacedID,
		}

		_, err = adapter.GetChannel(ctx, identity)
		require.NoError(t, err)

		_, err = transaction.Run(ctx, adapter, func(ctx context.Context) (v4.ManagedChannel, error) {
			return adapter.UpdateChannel(ctx, v4.UpdateChannelAdapterInput{
				UpdateChannelInput: v4.UpdateChannelInput{
					NamespacedID: channel.NamespacedID,
					Name:         new("traced"),
				},
			})
		})
		require.NoError(t, err)

		_, err = adapter.ListChannels(ctx, v4.ListChannelsInput{
			ListInput: v4.ListInput{
				Namespace: channel.Namespace,
			},
		})
		require.NoError(t, err)
		require.NoError(t, transaction.RunWithNoValue(ctx, adapter, func(ctx context.Context) error {
			return adapter.DeleteChannel(ctx, v4.DeleteChannelAdapterInput{
				DeleteChannelInput: identity,
				Generation:         2,
				ReconcileStatus:    v4.ChannelReconcileStatusUnknown,
				ReconcileNextAt:    time.Now().UTC(),
			})
		}))

		spans := recorder.Ended()[start:]
		require.Len(t, spans, 5)

		names := make(map[string]bool)

		for _, span := range spans {
			names[span.Name()] = true
			require.Equal(t, parent.SpanContext().SpanID(), span.Parent().SpanID())
			require.Equal(t, codes.Ok, span.Status().Code)
		}

		require.True(t, names["notification.adapter.create_channel"])
		require.True(t, names["notification.adapter.get_channel"])
		require.True(t, names["notification.adapter.update_channel"])
		require.True(t, names["notification.adapter.delete_channel"])
		require.True(t, names["notification.adapter.list_channels"])
	})
}

func TestAdapterValidation(t *testing.T) {
	// Given an unconfigured Ent client, validation must fail before any database operation.
	recorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { require.NoError(t, tracerProvider.Shutdown(context.WithoutCancel(t.Context()))) })

	adapter, err := notificationadapter.New(notificationadapter.Config{
		Client: entdb.NewClient(),
		Logger: testutils.NewDiscardLogger(t),
		Tracer: tracerProvider.Tracer("notification-validation-test"),
	})
	require.NoError(t, err)

	t.Run("Create", func(t *testing.T) {
		_, err := adapter.CreateChannel(t.Context(), v4.CreateChannelAdapterInput{
			CreateChannelInput: v4.CreateChannelInput{},

			Generation:      1,
			ReconcileStatus: v4.ChannelReconcileStatusUnknown,
			ReconcileNextAt: time.Now().UTC(),
		})
		require.ErrorAs(t, err, new(*models.GenericValidationError))
	})

	t.Run("PointerConfigCreate", func(t *testing.T) {
		// Given unusable storage, pointer configs must fail validation before accessing the database.
		type test struct {
			name   string
			config *v4.WebhookConfig
		}

		cases := []test{
			{
				name: "Pointer",
				config: &v4.WebhookConfig{
					URL: "https://example.com/rejected",
				},
			},
			{
				name:   "TypedNil",
				config: nil,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				result, err := adapter.CreateChannel(t.Context(), v4.CreateChannelAdapterInput{
					CreateChannelInput: v4.CreateChannelInput{
						Namespace:   "ns-test",
						ChannelType: v4.ChannelTypeWebhook,
						Name:        "webhook",
						Config:      tc.config,
					},

					Generation:      1,
					ReconcileStatus: v4.ChannelReconcileStatusUnknown,
					ReconcileNextAt: time.Now().UTC(),
				})
				require.Nil(t, result)
				require.ErrorAs(t, err, new(*models.GenericValidationError))
				require.ErrorContains(t, err, "expected WebhookConfig value")
			})
		}
	})

	t.Run("Get", func(t *testing.T) {
		_, err := adapter.GetChannel(t.Context(), v4.GetChannelInput{})
		require.ErrorAs(t, err, new(*models.GenericValidationError))
	})

	t.Run("Update", func(t *testing.T) {
		_, err := adapter.UpdateChannel(t.Context(), v4.UpdateChannelAdapterInput{
			UpdateChannelInput: v4.UpdateChannelInput{},
		})
		require.ErrorAs(t, err, new(*models.GenericValidationError))
	})

	t.Run("EmptyUpdate", func(t *testing.T) {
		identity := models.NamespacedID{
			Namespace: ulid.Make().String(),
			ID:        ulid.Make().String(),
		}
		_, err := adapter.UpdateChannel(t.Context(), v4.UpdateChannelAdapterInput{
			UpdateChannelInput: v4.UpdateChannelInput{
				NamespacedID: identity,
			},
		})
		require.ErrorAs(t, err, new(*models.GenericValidationError))
		require.ErrorContains(t, err, "at least one channel update field")

		t.Run("EmptyConfig", func(t *testing.T) {
			_, err := adapter.UpdateChannel(t.Context(), v4.UpdateChannelAdapterInput{
				UpdateChannelInput: v4.UpdateChannelInput{
					NamespacedID: identity,
					Config:       v4.WebhookConfigUpdate{},
				},
			})
			require.ErrorAs(t, err, new(*models.GenericValidationError))
			require.ErrorContains(t, err, "at least one channel update field")
		})
	})

	t.Run("PointerConfigUpdate", func(t *testing.T) {
		// Given an unconfigured database, pointer configurations must fail at validation.
		type test struct {
			name   string
			config *v4.WebhookConfigUpdate
		}

		cases := []test{
			{
				name: "Pointer",
				config: &v4.WebhookConfigUpdate{
					URL: new("https://example.com/rejected"),
				},
			},
			{
				name:   "TypedNil",
				config: nil,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := adapter.UpdateChannel(t.Context(), v4.UpdateChannelAdapterInput{
					UpdateChannelInput: v4.UpdateChannelInput{
						NamespacedID: models.NamespacedID{
							Namespace: ulid.Make().String(),
							ID:        ulid.Make().String(),
						},
						Config: tc.config,
					},
				})
				require.ErrorAs(t, err, new(*models.GenericValidationError))
				require.ErrorContains(t, err, "expected WebhookConfigUpdate value")
			})
		}
	})

	t.Run("Delete", func(t *testing.T) {
		err := adapter.DeleteChannel(t.Context(), v4.DeleteChannelAdapterInput{
			DeleteChannelInput: v4.DeleteChannelInput{},

			Generation:      1,
			ReconcileStatus: v4.ChannelReconcileStatusUnknown,
			ReconcileNextAt: time.Now().UTC(),
		})
		require.ErrorAs(t, err, new(*models.GenericValidationError))
	})

	t.Run("List", func(t *testing.T) {
		_, err := adapter.ListChannels(t.Context(), v4.ListChannelsInput{})
		require.ErrorAs(t, err, new(*models.GenericValidationError))
	})

	t.Run("Rule", func(t *testing.T) {
		// Given an unconfigured database, invalid inputs must fail before transaction binding.
		t.Run("Create", func(t *testing.T) {
			_, err := adapter.CreateRule(t.Context(), v4.CreateRuleInput{})
			require.ErrorAs(t, err, new(*models.GenericValidationError))
		})

		t.Run("Get", func(t *testing.T) {
			_, err := adapter.GetRule(t.Context(), v4.GetRuleInput{})
			require.ErrorAs(t, err, new(*models.GenericValidationError))
		})

		t.Run("EmptyUpdate", func(t *testing.T) {
			_, err := adapter.UpdateRule(t.Context(), v4.UpdateRuleInput{
				NamespacedID: models.NamespacedID{
					Namespace: ulid.Make().String(),
					ID:        ulid.Make().String(),
				},
			})
			require.ErrorAs(t, err, new(*models.GenericValidationError))
			require.ErrorContains(t, err, "at least one rule update field")
		})

		t.Run("Delete", func(t *testing.T) {
			err := adapter.DeleteRule(t.Context(), v4.DeleteRuleInput{})
			require.ErrorAs(t, err, new(*models.GenericValidationError))
		})

		t.Run("List", func(t *testing.T) {
			_, err := adapter.ListRules(t.Context(), v4.ListRulesInput{})
			require.ErrorAs(t, err, new(*models.GenericValidationError))
		})
	})

	t.Run("Event", func(t *testing.T) {
		// Given no usable database, when inputs are invalid, then each operation fails in validation.
		valid := v4.CreateEventInput{
			Namespace: ulid.Make().String(),
			EventType: v4.EventType{
				Name:    "invoice.created",
				Version: 1,
			},
			Payload: json.RawMessage(`{}`),
		}
		type test struct {
			name string
			call func() error
		}

		cases := []test{
			{
				name: "Create",
				call: func() error {
					_, err := adapter.CreateEvent(t.Context(), v4.CreateEventInput{})

					return err
				},
			},
			{
				name: "Get",
				call: func() error {
					_, err := adapter.GetEvent(t.Context(), v4.GetEventInput{})

					return err
				},
			},
			{
				name: "List",
				call: func() error {
					_, err := adapter.ListEvents(t.Context(), v4.ListEventsInput{})

					return err
				},
			},
			{
				name: "ListFilter",
				call: func() error {
					_, err := adapter.ListEvents(t.Context(), v4.ListEventsInput{
						ListInput: v4.ListInput{
							Namespace: valid.Namespace,
						},
						EventType: &filter.FilterString{
							Eq: new("x"),
							Ne: new("y"),
						},
					})

					return err
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				require.ErrorAs(t, tc.call(), new(*models.GenericValidationError))
			})
		}
	})

	t.Run("Delivery", func(t *testing.T) {
		// Given no usable database, invalid input fails inside its operation span before persistence.
		id := models.NamespacedID{
			Namespace: ulid.Make().String(),
			ID:        ulid.Make().String(),
		}
		type test struct {
			name string
			call func() error
		}

		cases := []test{
			{
				name: "Create",
				call: func() error {
					return adapter.CreateEventDeliveryStatuses(t.Context(), v4.CreateEventDeliveryStatusInput{})
				},
			},
			{
				name: "Get",
				call: func() error {
					_, err := adapter.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{})

					return err
				},
			},
			{
				name: "List",
				call: func() error {
					_, err := adapter.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{})

					return err
				},
			},
			{
				name: "Update",
				call: func() error {
					_, err := adapter.UpdateEventDeliveryStatus(t.Context(), v4.UpdateEventDeliveryStatusInput{})

					return err
				},
			},
			{
				name: "EmptyUpdate",
				call: func() error {
					_, err := adapter.UpdateEventDeliveryStatus(t.Context(), v4.UpdateEventDeliveryStatusInput{
						NamespacedID: id,
					})

					return err
				},
			},
			{
				name: "InvalidAttempt",
				call: func() error {
					_, err := adapter.UpdateEventDeliveryStatus(t.Context(), v4.UpdateEventDeliveryStatusInput{
						NamespacedID: id,
						Attempts: &[]v4.EventDeliveryAttempt{{
							State: "unknown",
						}},
					})

					return err
				},
			},
			{
				name: "InvalidFilter",
				call: func() error {
					_, err := adapter.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{
						ListInput: v4.ListInput{
							Namespace: id.Namespace,
						},
						State: &filter.FilterString{
							Eq: new("pending"),
							Ne: new("failed"),
						},
					})

					return err
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				require.ErrorAs(t, tc.call(), new(*models.GenericValidationError))
			})
		}
	})

	// Then validation failures are recorded in their operation spans.
	spans := recorder.Ended()
	require.NotEmpty(t, spans)

	for _, span := range spans {
		assert.Equal(t, codes.Error, span.Status().Code)
	}
}

func TestFromDBNotificationEvent(t *testing.T) {
	// Given malformed persisted content, when mapped, then errors describe the stored field.
	type test struct {
		name string

		entity  *entdb.NotificationEvent
		message string
	}

	cases := []test{
		{
			name:    "Nil",
			message: "nil entity",
		},
		{
			name: "LegacyType",
			entity: &entdb.NotificationEvent{
				Type:    string(notification.EventTypeInvoiceCreated),
				Payload: json.RawMessage(`{}`),
			},
			message: "invalid stored event type",
		},
		{
			name: "InvalidPayload",
			entity: &entdb.NotificationEvent{
				Type:    "v1.invoice.created",
				Payload: json.RawMessage(`{`),
			},
			message: "invalid stored event payload",
		},
		{
			name: "InvalidSnapshotJSON",
			entity: &entdb.NotificationEvent{
				Type:         "v1.invoice.created",
				Payload:      json.RawMessage(`{}`),
				RuleSnapshot: json.RawMessage(`{`),
			},
			message: "invalid stored rule snapshot",
		},
		{
			name: "InvalidSnapshot",
			entity: &entdb.NotificationEvent{
				Type:         "v1.invoice.created",
				Payload:      json.RawMessage(`{}`),
				RuleSnapshot: json.RawMessage(`{}`),
			},
			message: "invalid stored rule snapshot",
		},
		{
			name: "DifferentSnapshotType",
			entity: &entdb.NotificationEvent{
				Type:         "v1.invoice.created",
				Payload:      json.RawMessage(`{}`),
				RuleSnapshot: json.RawMessage(`{"Name":"rule","Revision":1,"EventType":{"Name":"invoice.updated","Version":1},"Configuration":{}}`),
			},
			message: "event type mismatch",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			actual, err := notificationadapter.FromDBNotificationEvent(tc.entity)
			require.Nil(t, actual)
			require.ErrorContains(t, err, tc.message)
		})
	}

	t.Run("IndependentCopies", func(t *testing.T) {
		// Given valid stored state, payload and annotation copies remain independent after mapping.
		entity := &entdb.NotificationEvent{
			Namespace:    "namespace",
			ID:           "event",
			Type:         "v1.invoice.created",
			Payload:      json.RawMessage(`{"a":1}`),
			Annotations:  models.Annotations{"key": "value"},
			ProviderData: v4.ProviderDataCollection{"svix": {"message_id": "original"}},
			CreatedAt:    time.Now().In(time.FixedZone("test", 3600)),
		}

		actual, err := notificationadapter.FromDBNotificationEvent(entity)
		require.NoError(t, err)
		require.Equal(t, time.UTC, actual.CreatedAt.Location())

		actual.Payload[0] = '['
		actual.Annotations["key"] = "changed"
		require.JSONEq(t, `{"a":1}`, string(entity.Payload))
		require.Equal(t, "value", entity.Annotations["key"])
		require.Equal(t, v4.ProviderDataCollection{"svix": {"message_id": "original"}}, actual.ProviderData)
	})
}

func TestFromDBNotificationEventDeliveryStatus(t *testing.T) {
	t.Run("NextAttempt", func(t *testing.T) {
		at := time.Date(2026, time.December, 4, 10, 0, 0, 123456000, time.FixedZone("test", 3600))

		type test struct {
			name   string
			stored *time.Time
			want   *time.Time
		}

		tests := []test{
			{
				name: "unset",
			},
			{
				name:   "UTC timestamp",
				stored: new(at.UTC()),
				want:   new(at.UTC()),
			},
			{
				name:   "non-UTC timestamp",
				stored: &at,
				want:   new(at.UTC()),
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				// Given a stored schedule, when mapped, then its instant is preserved in an independent UTC value.
				entity := &entdb.NotificationEventDeliveryStatus{
					State:              "pending",
					DispatchGeneration: 1,
					NextAttemptAt:      tt.stored,
				}

				actual, err := notificationadapter.FromDBNotificationEventDeliveryStatus(entity)
				require.NoError(t, err)
				require.Equal(t, tt.want, actual.NextAttempt)

				if tt.stored == nil {
					return
				}

				require.Equal(t, time.UTC, actual.NextAttempt.Location())

				before := *entity.NextAttemptAt
				*actual.NextAttempt = actual.NextAttempt.Add(time.Hour)

				require.Equal(t, before, *entity.NextAttemptAt)
			})
		}
	})

	// Given malformed persisted fields, when mapped, then structural errors are reported.
	type test struct {
		name string

		entity  *entdb.NotificationEventDeliveryStatus
		message string
	}

	cases := []test{
		{
			name:    "Nil",
			message: "nil entity",
		},
		{
			name: "State",
			entity: &entdb.NotificationEventDeliveryStatus{
				State:              "PENDING",
				DispatchGeneration: 1,
			},
			message: "invalid stored delivery state",
		},
		{
			name: "Generation",
			entity: &entdb.NotificationEventDeliveryStatus{
				State: "pending",
			},
			message: "invalid stored dispatch generation",
		},
		{
			name: "NegativeGeneration",
			entity: &entdb.NotificationEventDeliveryStatus{
				State:              "pending",
				DispatchGeneration: -1,
			},
			message: "invalid stored dispatch generation",
		},
		{
			name: "OverflowGeneration",
			entity: &entdb.NotificationEventDeliveryStatus{
				State:              "pending",
				DispatchGeneration: math.MaxInt32 + 1,
			},
			message: "invalid stored dispatch generation",
		},
		{
			name: "AttemptsJSON",
			entity: &entdb.NotificationEventDeliveryStatus{
				State:              "pending",
				DispatchGeneration: 1,
				Attempts:           json.RawMessage(`{`),
			},
			message: "invalid stored delivery attempts",
		},
		{
			name: "AttemptsObject",
			entity: &entdb.NotificationEventDeliveryStatus{
				State:              "pending",
				DispatchGeneration: 1,
				Attempts:           json.RawMessage(`{}`),
			},
			message: "invalid stored delivery attempts",
		},
		{
			name: "AttemptFields",
			entity: &entdb.NotificationEventDeliveryStatus{
				State:              "pending",
				DispatchGeneration: 1,
				Attempts:           json.RawMessage(`[{"State":"success"}]`),
			},
			message: "invalid stored delivery attempts[0]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			actual, err := notificationadapter.FromDBNotificationEventDeliveryStatus(tc.entity)
			require.Nil(t, actual)
			require.ErrorContains(t, err, tc.message)
		})
	}

	t.Run("IndependentCopiesAndOpaqueResponses", func(t *testing.T) {
		// Given provider-specific JSON and local timestamps, mapping preserves opaque responses and normalizes times to UTC.
		at := time.Date(2026, time.October, 28, 10, 0, 0, 0, time.FixedZone("test", 3600))
		attempts := json.RawMessage(fmt.Sprintf(`[{"state":"failed","timestamp":%q,"response":{"unknown":[1,{"nested":true}]},"provider_data":{"svix":{"attempt_id":"original"}}}]`, at.Format(time.RFC3339Nano)))

		entity := &entdb.NotificationEventDeliveryStatus{
			Namespace:          "namespace",
			ID:                 "status",
			EventID:            "event",
			ChannelID:          "channel",
			State:              "pending",
			DispatchGeneration: 3,
			CreatedAt:          at,
			UpdatedAt:          at,
			Attempts:           attempts,
			ProviderData:       v4.ProviderDataCollection{"svix": {"key": "original"}},
			Annotations:        models.Annotations{"key": "original"},
		}

		actual, err := notificationadapter.FromDBNotificationEventDeliveryStatus(entity)
		require.NoError(t, err)
		require.Equal(t, time.UTC, actual.CreatedAt.Location())
		require.Equal(t, time.UTC, actual.UpdatedAt.Location())
		require.Equal(t, at.UTC(), actual.Attempts[0].Timestamp)
		require.Equal(t, time.UTC, actual.Attempts[0].Timestamp.Location())
		require.JSONEq(t, `{"unknown":[1,{"nested":true}]}`, string(actual.Attempts[0].Response))

		actual.Attempts[0].Response[0] = '['
		actual.Attempts[0].ProviderData["svix"]["attempt_id"] = "changed"
		actual.Annotations["key"] = "changed"
		require.Equal(t, v4.ProviderDataCollection{"svix": {"key": "original"}}, actual.ProviderData)
		require.Equal(t, "original", entity.Annotations["key"])

		again, err := notificationadapter.FromDBNotificationEventDeliveryStatus(entity)
		require.NoError(t, err)
		require.JSONEq(t, `{"unknown":[1,{"nested":true}]}`, string(again.Attempts[0].Response))
		require.Equal(t, "original", again.Attempts[0].ProviderData["svix"]["attempt_id"])
	})
}

func TestAdapterEmptyDestinations(t *testing.T) {
	adapter, err := notificationadapter.New(notificationadapter.Config{
		Client: entdb.NewClient(),
		Logger: testutils.NewDiscardLogger(t),
		Tracer: sdktrace.NewTracerProvider().Tracer("empty-destinations"),
	})
	require.NoError(t, err)

	type test struct {
		name   string
		inputs []v4.CreateEventDeliveryStatusInput
	}

	cases := []test{
		{name: "Nil"},
		{
			name:   "Empty",
			inputs: []v4.CreateEventDeliveryStatusInput{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, adapter.CreateEventDeliveryStatuses(t.Context(), tc.inputs...))
		})
	}
}

// decodeJSONWithNumbers keeps structural comparisons sensitive to numeric precision.
func decodeJSONWithNumbers(t *testing.T, data json.RawMessage) any {
	t.Helper()

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()

	var result any
	require.NoError(t, decoder.Decode(&result))

	return result
}

func TestFromDBNotificationChannelProviderData(t *testing.T) {
	type test struct {
		name string
		data v4.ProviderDataCollection
	}

	cases := []test{
		{
			name: "Unset",
			data: nil,
		},
		{
			name: "Empty",
			data: v4.ProviderDataCollection{},
		},
		{
			name: "PopulatedProviders",
			data: v4.ProviderDataCollection{
				"svix":  {"endpoint_id": "endpoint"},
				"other": {"id": "other"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Given typed provider data stored on a valid webhook Channel.
			entity := &entdb.NotificationChannel{
				Type:         notification.ChannelTypeWebhook,
				Config:       json.RawMessage(`{"url":"https://example.com/webhook"}`),
				ProviderData: tc.data,
			}

			// When the adapter maps the stored Channel.
			channel, err := notificationadapter.FromDBNotificationChannel(entity)
			require.NoError(t, err)

			// Then the provider values, including nil and empty collections, are preserved.
			actual := channel.(*v4.WebhookChannel)
			require.Equal(t, tc.data, actual.ProviderData)
		})
	}
}
