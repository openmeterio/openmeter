package rules

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/api/v3/apierrors"
	"github.com/openmeterio/openmeter/api/v3/filters"
	apiv3models "github.com/openmeterio/openmeter/api/v3/models"
	"github.com/openmeterio/openmeter/api/v3/response"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination/v2"
	"github.com/openmeterio/openmeter/pkg/sortx"
)

// fakeRuleService records the input of each call and returns the configured
// result.
type fakeRuleService struct {
	v4.UnimplementedService

	listResult pagination.Result[v4.Rule]
	listInput  *v4.ListRulesInput

	rule *v4.Rule
	err  error

	createInput  *v4.CreateRuleInput
	replaceInput *v4.ReplaceRuleInput
	getID        *models.NamespacedID
	deleteID     *models.NamespacedID
}

func (f *fakeRuleService) ListRules(_ context.Context, input v4.ListRulesInput) (pagination.Result[v4.Rule], error) {
	f.listInput = &input

	return f.listResult, f.err
}

func (f *fakeRuleService) CreateRule(_ context.Context, input v4.CreateRuleInput) (*v4.Rule, error) {
	f.createInput = &input

	return f.rule, f.err
}

func (f *fakeRuleService) GetRule(_ context.Context, id models.NamespacedID) (*v4.Rule, error) {
	f.getID = &id

	return f.rule, f.err
}

func (f *fakeRuleService) ReplaceRule(_ context.Context, input v4.ReplaceRuleInput) (*v4.Rule, error) {
	f.replaceInput = &input

	return f.rule, f.err
}

func (f *fakeRuleService) DeleteRule(_ context.Context, id models.NamespacedID) error {
	f.deleteID = &id

	return f.err
}

func newTestHandler(service v4.RuleService) Handler {
	return New(func(context.Context) (string, error) { return "ns", nil }, service)
}

func newRequest(t *testing.T, method string, body string) *http.Request {
	t.Helper()

	var r *http.Request
	if body == "" {
		r = httptest.NewRequestWithContext(t.Context(), method, "/", nil)
	} else {
		r = httptest.NewRequestWithContext(t.Context(), method, "/", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}

	return r.WithContext(context.WithValue(r.Context(), middleware.RequestIDKey, "test-request-id"))
}

func listRules(t *testing.T, h Handler, params ListNotificationRulesParams) *httptest.ResponseRecorder {
	t.Helper()

	rec := httptest.NewRecorder()
	h.ListNotificationRules().With(params).ServeHTTP(rec, newRequest(t, http.MethodGet, ""))

	return rec
}

func newTestRule() v4.Rule {
	return v4.Rule{
		NamespacedID: models.NamespacedID{Namespace: "ns", ID: "01J0000000000000000000RUL1"},
		ManagedModel: models.ManagedModel{
			CreatedAt: time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC),
			UpdatedAt: time.Date(2026, 11, 20, 10, 0, 1, 0, time.UTC),
		},
		RuleSpec: v4.RuleSpec{
			EventType:     v4.EventType{Name: "billing.invoice.created", Version: 1},
			Name:          "Invoice created",
			Configuration: json.RawMessage(`{"features":["f1"]}`),
		},
		Revision: 3,
	}
}

func TestListNotificationRules(t *testing.T) {
	t.Run("filters", func(t *testing.T) {
		type testCase struct {
			name         string
			params       ListNotificationRulesParams
			wantStatus   int
			wantTypes    []v4.EventType
			wantDisabled *bool
			wantDeleted  bool
		}

		invoiceCreated := v4.EventType{Name: "billing.invoice.created", Version: 1}
		invoiceUpdated := v4.EventType{Name: "billing.invoice.updated", Version: 1}

		for _, tc := range []testCase{
			{
				name: "event_type eq",
				params: ListNotificationRulesParams{Filter: &apiv3models.ListNotificationRulesParamsFilter{
					EventType: &filters.FilterStringExact{Eq: lo.ToPtr("v1.billing.invoice.created")},
				}},
				wantStatus: http.StatusOK,
				wantTypes:  []v4.EventType{invoiceCreated},
			},
			{
				name: "event_type oeq",
				params: ListNotificationRulesParams{Filter: &apiv3models.ListNotificationRulesParamsFilter{
					EventType: &filters.FilterStringExact{Oeq: []string{"v1.billing.invoice.created", "v1.billing.invoice.updated"}},
				}},
				wantStatus: http.StatusOK,
				wantTypes:  []v4.EventType{invoiceCreated, invoiceUpdated},
			},
			{
				name: "legacy event type is not canonical",
				params: ListNotificationRulesParams{Filter: &apiv3models.ListNotificationRulesParamsFilter{
					EventType: &filters.FilterStringExact{Eq: lo.ToPtr("invoice.created")},
				}},
				wantStatus: http.StatusBadRequest,
			},
			{
				name: "event_type neq is not supported",
				params: ListNotificationRulesParams{Filter: &apiv3models.ListNotificationRulesParamsFilter{
					EventType: &filters.FilterStringExact{Neq: lo.ToPtr("v1.billing.invoice.created")},
				}},
				wantStatus: http.StatusBadRequest,
			},
			{
				name: "disabled",
				params: ListNotificationRulesParams{Filter: &apiv3models.ListNotificationRulesParamsFilter{
					Disabled: &filters.FilterBoolean{Eq: lo.ToPtr(false)},
				}},
				wantStatus:   http.StatusOK,
				wantDisabled: lo.ToPtr(false),
			},
			{
				name:        "include deleted",
				params:      ListNotificationRulesParams{IncludeDeleted: lo.ToPtr(true)},
				wantStatus:  http.StatusOK,
				wantDeleted: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// given a service that lists nothing
				service := &fakeRuleService{}

				// when the list is requested with the parameters
				rec := listRules(t, newTestHandler(service), tc.params)

				// then they reach the service, or the request is rejected
				require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())

				if tc.wantStatus != http.StatusOK {
					assert.Nil(t, service.listInput, "a rejected request must not reach the service")

					return
				}

				require.NotNil(t, service.listInput)
				assert.Equal(t, "ns", service.listInput.Namespace)
				assert.Equal(t, tc.wantTypes, service.listInput.EventTypes)
				assert.Equal(t, tc.wantDisabled, service.listInput.Disabled)
				assert.Equal(t, tc.wantDeleted, service.listInput.IncludeDeleted)
			})
		}
	})

	t.Run("sort", func(t *testing.T) {
		for name, tc := range map[string]struct {
			sort      *string
			wantOrder sortx.Order
			wantErr   bool
		}{
			"default is oldest first": {wantOrder: sortx.OrderAsc},
			"created_at":              {sort: lo.ToPtr("created_at"), wantOrder: sortx.OrderAsc},
			"created_at asc":          {sort: lo.ToPtr("created_at asc"), wantOrder: sortx.OrderAsc},
			"created_at desc":         {sort: lo.ToPtr("created_at desc"), wantOrder: sortx.OrderDesc},
			"unsupported field":       {sort: lo.ToPtr("name"), wantErr: true},
			"unsupported id":          {sort: lo.ToPtr("id desc"), wantErr: true},
			"malformed order":         {sort: lo.ToPtr("created_at sideways"), wantErr: true},
			"too many parts":          {sort: lo.ToPtr("created_at asc extra"), wantErr: true},
			"empty":                   {sort: lo.ToPtr(""), wantErr: true},
		} {
			t.Run(name, func(t *testing.T) {
				// given a service that lists nothing
				service := &fakeRuleService{}

				// when the list is requested with the sort
				rec := listRules(t, newTestHandler(service), ListNotificationRulesParams{Sort: tc.sort})

				// then the order reaches the service, or the request is rejected
				if tc.wantErr {
					assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
					assert.Nil(t, service.listInput, "a rejected request must not reach the service")

					return
				}

				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				require.NotNil(t, service.listInput)
				assert.Equal(t, tc.wantOrder, service.listInput.Order)
			})
		}
	})

	t.Run("id, name and time filters", func(t *testing.T) {
		// given filters on id, name, created_at and updated_at
		from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		to := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		service := &fakeRuleService{}

		// when the list is requested
		rec := listRules(t, newTestHandler(service), ListNotificationRulesParams{Filter: &apiv3models.ListNotificationRulesParamsFilter{
			Id:        &filters.FilterULID{Eq: lo.ToPtr("01J0000000000000000000AAAA")},
			Name:      &filters.FilterString{Oeq: []string{"a", "b"}},
			CreatedAt: &filters.FilterDateTime{Gte: &from},
			UpdatedAt: &filters.FilterDateTime{Lt: &to},
		}})

		// then the service gets them as predicates
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NotNil(t, service.listInput)
		assert.Equal(t, &filter.FilterULID{FilterString: filter.FilterString{Eq: lo.ToPtr("01J0000000000000000000AAAA")}}, service.listInput.ID)
		assert.Equal(t, &filter.FilterString{In: &[]string{"a", "b"}}, service.listInput.Name)
		assert.Equal(t, &filter.FilterTime{Gte: &from}, service.listInput.CreatedAt)
		assert.Equal(t, &filter.FilterTime{Lt: &to}, service.listInput.UpdatedAt)
	})

	t.Run("default page size and empty page", func(t *testing.T) {
		// given a service with no rules
		service := &fakeRuleService{}

		// when the list is requested without a page
		rec := listRules(t, newTestHandler(service), ListNotificationRulesParams{})

		// then the default size applies and the empty page has null next and previous
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, defaultListNotificationRulesPageSize, service.listInput.Page.Size)
		assert.JSONEq(t, `{"data":[],"meta":{"page":{"next":null,"previous":null,"size":20}}}`, rec.Body.String())
	})

	t.Run("cursor round trip and next/previous meta", func(t *testing.T) {
		// given a page of two rules with more rules on both sides
		first := newTestRule()
		first.CreatedAt = time.Date(2026, 11, 20, 10, 0, 0, 123456789, time.UTC)

		second := newTestRule()
		second.ID = "01J0000000000000000000RUL2"
		second.CreatedAt = time.Date(2026, 11, 20, 10, 0, 5, 0, time.UTC)

		service := &fakeRuleService{listResult: pagination.Result[v4.Rule]{
			Items:          []v4.Rule{first, second},
			NextCursor:     lo.ToPtr(pagination.NewCursor(second.CreatedAt, second.ID)),
			PreviousCursor: lo.ToPtr(pagination.NewCursor(first.CreatedAt, first.ID)),
		}}
		h := newTestHandler(service)

		// when the first page is listed
		rec := listRules(t, h, ListNotificationRulesParams{Page: &apiv3models.CursorPaginationQuery{Size: lo.ToPtr(2)}})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var body response.CursorPaginationResponse[apiv3models.BillingNotificationRule]
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))

		// then the order is kept and the cursors are the (created_at, id) of the edge items
		require.Len(t, body.Data, 2)

		wantFirst := pagination.NewCursor(first.CreatedAt, first.ID).Encode()
		wantLast := pagination.NewCursor(second.CreatedAt, second.ID).Encode()
		assert.Equal(t, wantLast, body.Meta.Page.Next.MustGet())
		assert.Equal(t, wantFirst, body.Meta.Page.Previous.MustGet())

		// when the previous cursor is sent back as page[before]
		previous := body.Meta.Page.Previous.MustGet()
		listRules(t, h, ListNotificationRulesParams{Page: &apiv3models.CursorPaginationQuery{Before: &previous}})

		// then the service gets it as the before cursor
		require.NotNil(t, service.listInput.Page.Before)
		assert.Equal(t, first.ID, service.listInput.Page.Before.ID)
		assert.True(t, first.CreatedAt.Equal(service.listInput.Page.Before.Time))
	})
}

func TestCreateNotificationRule(t *testing.T) {
	create := func(t *testing.T, service *fakeRuleService, body string) *httptest.ResponseRecorder {
		t.Helper()

		rec := httptest.NewRecorder()
		newTestHandler(service).CreateNotificationRule().ServeHTTP(rec, newRequest(t, http.MethodPost, body))

		return rec
	}

	t.Run("passes the configuration through as written", func(t *testing.T) {
		// given a service that returns the stored rule
		rule := newTestRule()
		service := &fakeRuleService{rule: &rule}

		// when a rule is created with a number float64 cannot represent
		rec := create(t, service, `{
			"event_type": "v1.billing.invoice.created",
			"name": "Invoice created",
			"disabled": true,
			"configuration": {"limit": 9007199254740993, "features": ["f1"]},
			"labels": {"team": "billing"}
		}`)

		// then the service input carries the raw JSON and the response is 201
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		require.NotNil(t, service.createInput)

		input := service.createInput
		assert.Equal(t, "ns", input.Namespace)
		assert.Equal(t, v4.EventType{Name: "billing.invoice.created", Version: 1}, input.EventType)
		assert.Equal(t, "Invoice created", input.Name)
		assert.True(t, input.Disabled)
		assert.JSONEq(t, `{"limit": 9007199254740993, "features": ["f1"]}`, string(input.Configuration))
		assert.Contains(t, string(input.Configuration), "9007199254740993")
		assert.Equal(t, models.Metadata{"team": "billing"}, input.Metadata)
	})

	t.Run("omitted optional fields map to defaults", func(t *testing.T) {
		// given a minimal body
		rule := newTestRule()
		service := &fakeRuleService{rule: &rule}

		// when the rule is created
		rec := create(t, service, `{"event_type":"v1.billing.invoice.created","name":"n"}`)

		// then there is no configuration and the rule is enabled
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		assert.Empty(t, service.createInput.Configuration)
		assert.False(t, service.createInput.Disabled)
		assert.Empty(t, service.createInput.Metadata)
	})

	t.Run("a null configuration is none", func(t *testing.T) {
		// given a body with an explicit null configuration
		rule := newTestRule()
		service := &fakeRuleService{rule: &rule}

		// when the rule is created
		rec := create(t, service, `{"event_type":"v1.billing.invoice.created","name":"n","configuration":null}`)

		// then it reaches the service as no configuration
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		assert.Empty(t, service.createInput.Configuration)
	})

	t.Run("bad requests do not reach the service", func(t *testing.T) {
		for name, body := range map[string]string{
			"legacy event type":        `{"event_type":"invoice.created","name":"n"}`,
			"missing event type":       `{"name":"n"}`,
			"configuration not object": `{"event_type":"v1.billing.invoice.created","name":"n","configuration":[1]}`,
			"configuration string":     `{"event_type":"v1.billing.invoice.created","name":"n","configuration":"x"}`,
			"invalid label key":        `{"event_type":"v1.billing.invoice.created","name":"n","labels":{"bad key!":"v"}}`,
			"malformed JSON":           `{`,
			"configuration number":     `{"event_type":"v1.billing.invoice.created","name":"n","configuration":5}`,
		} {
			t.Run(name, func(t *testing.T) {
				service := &fakeRuleService{}

				rec := create(t, service, body)

				assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				assert.Nil(t, service.createInput)
			})
		}
	})
}

func TestToAPIBillingNotificationRule(t *testing.T) {
	t.Run("responses carry every defined field", func(t *testing.T) {
		// given a rule without configuration, metadata, annotations or deletion
		rule := newTestRule()
		rule.Configuration = nil
		service := &fakeRuleService{rule: &rule}

		// when it is fetched
		rec := httptest.NewRecorder()
		newTestHandler(service).GetNotificationRule().With(rule.ID).ServeHTTP(rec, newRequest(t, http.MethodGet, ""))

		// then the configuration is an empty object, labels are {} and deleted_at is null
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, &models.NamespacedID{Namespace: "ns", ID: rule.ID}, service.getID)
		assert.JSONEq(t, `{
			"id": "01J0000000000000000000RUL1",
			"event_type": "v1.billing.invoice.created",
			"name": "Invoice created",
			"disabled": false,
			"configuration": {},
			"revision": 3,
			"labels": {},
			"created_at": "2026-11-20T10:00:00Z",
			"updated_at": "2026-11-20T10:00:01Z",
			"deleted_at": null
		}`, rec.Body.String())
	})

	t.Run("configuration and deleted_at", func(t *testing.T) {
		// given a deleted rule with a configuration
		rule := newTestRule()
		deletedAt := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)
		rule.DeletedAt = &deletedAt

		// when it is mapped
		out, err := ToAPIBillingNotificationRule(rule)
		require.NoError(t, err)

		// then the configuration is kept as stored
		assert.JSONEq(t, `{"features":["f1"]}`, string(out.Configuration))
		assert.Equal(t, deletedAt, out.DeletedAt.MustGet())
	})

	t.Run("a null stored configuration is an empty object", func(t *testing.T) {
		rule := newTestRule()
		rule.Configuration = json.RawMessage(`null`)

		got, err := ToAPIBillingNotificationRule(rule)
		require.NoError(t, err)
		assert.JSONEq(t, `{}`, string(got.Configuration))
	})

	t.Run("a stored configuration that is not an object is an error", func(t *testing.T) {
		rule := newTestRule()
		rule.Configuration = json.RawMessage(`[1]`)

		_, err := ToAPIBillingNotificationRule(rule)
		require.Error(t, err)
	})
}

func TestReplaceNotificationRule(t *testing.T) {
	// given a service that returns the replaced rule
	rule := newTestRule()
	service := &fakeRuleService{rule: &rule}

	// when the rule is replaced
	rec := httptest.NewRecorder()
	newTestHandler(service).UpdateNotificationRule().With(rule.ID).ServeHTTP(rec, newRequest(t, http.MethodPut,
		`{"event_type":"v1.billing.invoice.updated","name":"n","configuration":{}}`))

	// then the input carries the id and the new event type, and the response is 200
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotNil(t, service.replaceInput)
	assert.Equal(t, models.NamespacedID{Namespace: "ns", ID: rule.ID}, service.replaceInput.NamespacedID)
	assert.Equal(t, v4.EventType{Name: "billing.invoice.updated", Version: 1}, service.replaceInput.EventType)
	assert.JSONEq(t, `{}`, string(service.replaceInput.Configuration))
}

func TestDeleteNotificationRule(t *testing.T) {
	t.Run("answers 204 without a body", func(t *testing.T) {
		// given a service that deletes the rule
		service := &fakeRuleService{}

		// when it is deleted
		rec := httptest.NewRecorder()
		newTestHandler(service).DeleteNotificationRule().With("01J0000000000000000000RUL1").ServeHTTP(rec, newRequest(t, http.MethodDelete, ""))

		// then it is 204 with an empty body
		require.Equal(t, http.StatusNoContent, rec.Code)
		assert.Empty(t, rec.Body.String())
		assert.Equal(t, &models.NamespacedID{Namespace: "ns", ID: "01J0000000000000000000RUL1"}, service.deleteID)
	})

	t.Run("not found", func(t *testing.T) {
		// given an unknown rule
		service := &fakeRuleService{err: models.NewGenericNotFoundError(errors.New("rule not found"))}

		// when it is deleted
		rec := httptest.NewRecorder()
		newTestHandler(service).DeleteNotificationRule().With("x").ServeHTTP(rec, newRequest(t, http.MethodDelete, ""))

		// then it is a 404 problem
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})
}

func TestUnimplementedServiceIsNotImplemented(t *testing.T) {
	h := newTestHandler(v4.UnimplementedService{})

	const body = `{"event_type":"v1.billing.invoice.created","name":"n"}`

	for name, serve := range map[string]func(rec *httptest.ResponseRecorder){
		"list": func(rec *httptest.ResponseRecorder) {
			h.ListNotificationRules().With(ListNotificationRulesParams{}).ServeHTTP(rec, newRequest(t, http.MethodGet, ""))
		},
		"create": func(rec *httptest.ResponseRecorder) {
			h.CreateNotificationRule().ServeHTTP(rec, newRequest(t, http.MethodPost, body))
		},
		"get": func(rec *httptest.ResponseRecorder) {
			h.GetNotificationRule().With("r-1").ServeHTTP(rec, newRequest(t, http.MethodGet, ""))
		},
		"replace": func(rec *httptest.ResponseRecorder) {
			h.UpdateNotificationRule().With("r-1").ServeHTTP(rec, newRequest(t, http.MethodPut, body))
		},
		"delete": func(rec *httptest.ResponseRecorder) {
			h.DeleteNotificationRule().With("r-1").ServeHTTP(rec, newRequest(t, http.MethodDelete, ""))
		},
	} {
		t.Run(name, func(t *testing.T) {
			// when an endpoint is served by the stand-in service
			rec := httptest.NewRecorder()
			serve(rec)

			// then it is a 501 problem
			assert.Equal(t, http.StatusNotImplemented, rec.Code)
			assert.Equal(t, apierrors.ContentTypeProblemValue, rec.Header().Get("Content-Type"))

			var problem struct {
				Status int `json:"status"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
			assert.Equal(t, http.StatusNotImplemented, problem.Status)
		})
	}
}
