package sync

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/llmcost"
)

// Rows in the shape of llm-prices' prices.json, trimmed to the fields the fetcher reads.
const llmPricesFixture = `{
  "schema": "https://github.com/Mattbusel/llm-prices#schema",
  "models": [
    {"provider": "anthropic", "model": "claude-sonnet-4-6", "name": "Claude Sonnet 4.6",
     "input": 3, "output": 15, "cache_read": 0.3, "cache_write": {"1h": 6, "5m": 3.75}},
    {"provider": "openai", "model": "gpt-5.6-luna", "name": "GPT-5.6 Luna",
     "input": 0.2, "output": 1.2, "cache_read": 0.02, "cache_write": {"12h": 0.5, "30m": 0.25}},
    {"provider": "together", "model": "Qwen/Qwen3.5-9B", "name": "Qwen3.5 9B",
     "input": 0.1, "output": 0.15, "cache_read": null, "cache_write": null},
    {"provider": "openai", "model": "gpt-image-2", "name": "GPT Image 2",
     "input": null, "output": null, "cache_read": null, "cache_write": null}
  ]
}`

func TestLLMPricesFetcher(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(llmPricesFixture))
	}))
	defer srv.Close()

	fetcher := &llmPricesFetcher{client: srv.Client(), url: srv.URL}
	require.Equal(t, llmcost.PriceSource("llm_prices"), fetcher.Source())

	prices, err := fetcher.Fetch(t.Context())
	require.NoError(t, err)

	byModel := map[string]llmcost.SourcePrice{}
	for _, p := range prices {
		byModel[p.ModelID] = p
	}

	// Rows without token prices are skipped.
	require.Len(t, prices, 3)
	require.NotContains(t, byModel, "gpt-image-2")

	// Prices are converted from per-million to per-token; the shortest cache lifetime wins.
	sonnet := byModel["claude-sonnet-4-6"]
	require.Equal(t, llmcost.Provider("anthropic"), sonnet.Provider)
	require.Equal(t, "Claude Sonnet 4.6", sonnet.ModelName)
	require.Equal(t, 0.000003, sonnet.Pricing.InputPerToken.InexactFloat64())
	require.Equal(t, 0.000015, sonnet.Pricing.OutputPerToken.InexactFloat64())
	require.Equal(t, 0.0000003, sonnet.Pricing.CacheReadPerToken.InexactFloat64())
	require.Equal(t, 0.00000375, sonnet.Pricing.CacheWritePerToken.InexactFloat64())

	luna := byModel["gpt-5.6-luna"]
	require.Equal(t, 0.00000025, luna.Pricing.CacheWritePerToken.InexactFloat64())

	// Provider ids follow models.dev, and the leading path segment is dropped like the
	// models.dev fetcher does, so both sources can agree on the same key.
	qwen := byModel["Qwen3.5-9B"]
	require.Equal(t, llmcost.Provider("togetherai"), qwen.Provider)
	require.Nil(t, qwen.Pricing.CacheReadPerToken)
	require.Nil(t, qwen.Pricing.CacheWritePerToken)
}

func TestLLMPricesFetcherAgreesWithAnotherSource(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(llmPricesFixture))
	}))
	defer srv.Close()

	// given models.dev-style prices for one model, cache rates included (a missing rate disagrees)
	other := &mockFetcher{
		source: "models_dev",
		prices: []llmcost.SourcePrice{
			makePriceWithOptional("models_dev", "anthropic", "claude-sonnet-4-6", 0.000003, 0.000015,
				lo.ToPtr(0.0000003), lo.ToPtr(0.00000375), nil),
		},
	}
	adapter := &mockAdapter{}

	// when both sources run with the default two-source agreement
	job := NewSyncJob(SyncJobConfig{
		Repo:     adapter,
		Logger:   slog.Default(),
		Fetchers: []Fetcher{other, &llmPricesFetcher{client: srv.Client(), url: srv.URL}},
	})
	require.NoError(t, job.Run(t.Context()))

	// then only the model both sources price is reconciled
	require.Len(t, adapter.upsertedPrices, 1)
	require.Equal(t, "claude-sonnet-4-6", adapter.upsertedPrices[0].ModelID)
}

func TestLLMPricesFetcherHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	_, err := (&llmPricesFetcher{client: srv.Client(), url: srv.URL}).Fetch(t.Context())
	require.ErrorContains(t, err, "502")
}
