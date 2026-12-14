package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/alpacahq/alpacadecimal"

	"github.com/openmeterio/openmeter/openmeter/llmcost"
)

// llmPricesURL is the price table of llm-prices (https://github.com/Mattbusel/llm-prices, MIT):
// one row per provider and model, USD per million tokens, each row citing the provider's pricing
// page and the date it was checked.
const llmPricesURL = "https://raw.githubusercontent.com/Mattbusel/llm-prices/main/prices.json"

// llmPricesProviders maps llm-prices provider ids that differ from models.dev's, so the same
// model from both sources lands on the same (provider, model_id) key.
var llmPricesProviders = map[string]string{
	"fireworks": "fireworks-ai",
	"together":  "togetherai",
}

type llmPricesTable struct {
	Models []llmPricesModel `json:"models"`
}

// llmPricesModel is one row of prices.json. Prices are USD per million tokens; null when the
// provider does not sell that token kind.
type llmPricesModel struct {
	Provider  string      `json:"provider"`
	Model     string      `json:"model"`
	Name      string      `json:"name"`
	Input     json.Number `json:"input"`
	Output    json.Number `json:"output"`
	CacheRead json.Number `json:"cache_read"`
	// CacheWrite is keyed by cache lifetime ("5m", "1h", "30m", "12h").
	CacheWrite map[string]json.Number `json:"cache_write"`
}

type llmPricesFetcher struct {
	client *http.Client
	url    string
}

// NewLLMPricesFetcher returns a Fetcher for the llm-prices table. It is not one of the
// DefaultFetchers; pass it in SyncJobConfig.Fetchers next to models.dev to require two
// independent sources to agree on a price.
func NewLLMPricesFetcher(client *http.Client) Fetcher {
	return &llmPricesFetcher{client: client, url: llmPricesURL}
}

func (f *llmPricesFetcher) Source() llmcost.PriceSource {
	return "llm_prices"
}

func (f *llmPricesFetcher) Fetch(ctx context.Context) ([]llmcost.SourcePrice, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := f.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch llm-prices: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("llm-prices returned status %d", resp.StatusCode)
	}

	var table llmPricesTable
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&table); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}

	now := time.Now().UTC()
	perMillion := alpacadecimal.NewFromInt(1_000_000)
	perToken := func(v json.Number) (*alpacadecimal.Decimal, error) {
		if v == "" {
			return nil, nil
		}

		d, err := alpacadecimal.NewFromString(v.String())
		if err != nil {
			return nil, err
		}

		d = d.Div(perMillion)

		return &d, nil
	}

	var prices []llmcost.SourcePrice

	for _, row := range table.Models {
		provider := strings.ToLower(row.Provider)
		if mapped, ok := llmPricesProviders[provider]; ok {
			provider = mapped
		}

		input, err := perToken(row.Input)
		if err != nil {
			return nil, fmt.Errorf("%s/%s input: %w", row.Provider, row.Model, err)
		}

		output, err := perToken(row.Output)
		if err != nil {
			return nil, fmt.Errorf("%s/%s output: %w", row.Provider, row.Model, err)
		}

		if provider == "" || input == nil || output == nil {
			continue
		}

		// Same id handling as the models.dev fetcher: drop the leading path segment
		// ("anthropic/claude-sonnet-4-6" on OpenRouter becomes "claude-sonnet-4-6").
		modelID := row.Model
		if parts := strings.SplitN(modelID, "/", 2); len(parts) == 2 {
			modelID = parts[1]
		}

		sp := llmcost.SourcePrice{
			Source:    f.Source(),
			Provider:  llmcost.Provider(provider),
			ModelID:   modelID,
			ModelName: row.Name,
			Pricing: llmcost.ModelPricing{
				InputPerToken:  *input,
				OutputPerToken: *output,
			},
			FetchedAt: now,
		}

		if sp.Pricing.CacheReadPerToken, err = perToken(row.CacheRead); err != nil {
			return nil, fmt.Errorf("%s/%s cache_read: %w", row.Provider, row.Model, err)
		}

		// The catalog keeps one cache write rate, so take the shortest lifetime: it is the
		// default one (5 minutes on Anthropic, 30 minutes on OpenAI).
		var shortest time.Duration
		for _, ttl := range slices.Sorted(maps.Keys(row.CacheWrite)) {
			d, err := time.ParseDuration(ttl)
			if err != nil || row.CacheWrite[ttl] == "" || (sp.Pricing.CacheWritePerToken != nil && d >= shortest) {
				continue
			}

			if sp.Pricing.CacheWritePerToken, err = perToken(row.CacheWrite[ttl]); err != nil {
				return nil, fmt.Errorf("%s/%s cache_write %s: %w", row.Provider, row.Model, ttl, err)
			}

			shortest = d
		}

		prices = append(prices, sp)
	}

	return prices, nil
}
