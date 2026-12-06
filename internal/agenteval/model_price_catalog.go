package agenteval

import (
	"fmt"
	"sort"
	"strings"
)

const OfficialModelPriceCatalogVersion = 2

// ModelPriceRate is an immutable official public-list-price snapshot. Monetary
// values are micro-USD per one million tokens, matching durable cost_micros.
type ModelPriceRate struct {
	Key                        string `json:"key"`
	UpstreamProvider           string `json:"upstream_provider"`
	Model                      string `json:"model"`
	Tier                       string `json:"tier"`
	Currency                   string `json:"currency"`
	InputMicrosPerMillion      int64  `json:"input_micros_per_million"`
	CacheReadMicrosPerMillion  int64  `json:"cache_read_micros_per_million"`
	CacheWriteMicrosPerMillion int64  `json:"cache_write_micros_per_million"`
	OutputMicrosPerMillion     int64  `json:"output_micros_per_million"`
	SourceURL                  string `json:"source_url"`
}

type OfficialModelPriceCatalog struct {
	Version     int              `json:"version"`
	Currency    string           `json:"currency"`
	RetrievedOn string           `json:"retrieved_on"`
	Rates       []ModelPriceRate `json:"rates"`
}

// FrozenOfficialModelPriceCatalog contains both requested model families so a
// GLM run and a DeepSeek run bind to one catalog digest rather than unrelated
// caller-supplied numbers. DeepSeek's official time-dependent tiers are kept as
// separate rates; the evaluator must explicitly select the applicable tier.
func FrozenOfficialModelPriceCatalog() OfficialModelPriceCatalog {
	return OfficialModelPriceCatalog{
		Version: OfficialModelPriceCatalogVersion, Currency: "USD", RetrievedOn: "2026-12-06",
		Rates: []ModelPriceRate{
			{
				Key: "zai/glm-5.3/standard", UpstreamProvider: "zai", Model: "glm-5.3", Tier: "standard", Currency: "USD",
				InputMicrosPerMillion: 1_400_000, CacheReadMicrosPerMillion: 260_000, OutputMicrosPerMillion: 4_400_000,
				SourceURL: "https://docs.z.ai/guides/overview/pricing",
			},
			{
				Key: "deepseek/deepseek-v4-pro/off_peak", UpstreamProvider: "deepseek", Model: "deepseek-v4-pro", Tier: "off_peak", Currency: "USD",
				InputMicrosPerMillion: 660_000, CacheReadMicrosPerMillion: 22_000, OutputMicrosPerMillion: 1_980_000,
				SourceURL: "https://api-docs.deepseek.com/quick_start/pricing/",
			},
			{
				Key: "deepseek/deepseek-v4-pro/peak", UpstreamProvider: "deepseek", Model: "deepseek-v4-pro", Tier: "peak", Currency: "USD",
				InputMicrosPerMillion: 1_320_000, CacheReadMicrosPerMillion: 44_000, OutputMicrosPerMillion: 3_960_000,
				SourceURL: "https://api-docs.deepseek.com/quick_start/pricing/",
			},
			{
				Key: "deepseek/deepseek-v4-flash/off_peak", UpstreamProvider: "deepseek", Model: "deepseek-v4-flash", Tier: "off_peak", Currency: "USD",
				InputMicrosPerMillion: 150_000, CacheReadMicrosPerMillion: 3_000, OutputMicrosPerMillion: 600_000,
				SourceURL: "https://api-docs.deepseek.com/quick_start/pricing/",
			},
			{
				Key: "deepseek/deepseek-v4-flash/peak", UpstreamProvider: "deepseek", Model: "deepseek-v4-flash", Tier: "peak", Currency: "USD",
				InputMicrosPerMillion: 300_000, CacheReadMicrosPerMillion: 6_000, OutputMicrosPerMillion: 1_200_000,
				SourceURL: "https://api-docs.deepseek.com/quick_start/pricing/",
			},
		},
	}
}

func (catalog OfficialModelPriceCatalog) Validate() error {
	if catalog.Version != OfficialModelPriceCatalogVersion || catalog.Currency != "USD" || strings.TrimSpace(catalog.RetrievedOn) == "" || len(catalog.Rates) < 2 {
		return fmt.Errorf("official model price catalog identity is invalid")
	}
	seen := make(map[string]struct{}, len(catalog.Rates))
	for index, rate := range catalog.Rates {
		if strings.TrimSpace(rate.Key) == "" || strings.TrimSpace(rate.UpstreamProvider) == "" || strings.TrimSpace(rate.Model) == "" || strings.TrimSpace(rate.Tier) == "" || rate.Currency != catalog.Currency ||
			rate.InputMicrosPerMillion <= 0 || rate.CacheReadMicrosPerMillion < 0 || rate.CacheReadMicrosPerMillion > rate.InputMicrosPerMillion || rate.CacheWriteMicrosPerMillion < 0 || rate.OutputMicrosPerMillion <= 0 ||
			!strings.HasPrefix(rate.SourceURL, "https://") {
			return fmt.Errorf("official model price rate %d is invalid", index)
		}
		identity := strings.ToLower(rate.Model) + "\x00" + strings.ToLower(rate.Tier)
		if _, duplicate := seen[identity]; duplicate {
			return fmt.Errorf("official model price rate %d is duplicated", index)
		}
		seen[identity] = struct{}{}
	}
	return nil
}

func (catalog OfficialModelPriceCatalog) SHA256() (string, error) {
	if err := catalog.Validate(); err != nil {
		return "", err
	}
	canonical := catalog
	canonical.Rates = append([]ModelPriceRate(nil), catalog.Rates...)
	sort.Slice(canonical.Rates, func(i, j int) bool { return canonical.Rates[i].Key < canonical.Rates[j].Key })
	return digestEvaluationValue(canonical)
}

// Resolve returns found=false for models outside this frozen catalog. A model
// with multiple time-dependent official tiers requires an explicit tier so a
// future run cannot silently reuse today's off-peak rate.
func (catalog OfficialModelPriceCatalog) Resolve(model, tier string) (rate ModelPriceRate, found bool, err error) {
	if err = catalog.Validate(); err != nil {
		return ModelPriceRate{}, false, err
	}
	model, tier = strings.ToLower(strings.TrimSpace(model)), strings.ToLower(strings.TrimSpace(tier))
	matches := make([]ModelPriceRate, 0, 2)
	for _, candidate := range catalog.Rates {
		if strings.ToLower(candidate.Model) == model {
			matches = append(matches, candidate)
		}
	}
	if len(matches) == 0 {
		return ModelPriceRate{}, false, nil
	}
	if tier == "" && len(matches) == 1 {
		return matches[0], true, nil
	}
	if tier == "" {
		return ModelPriceRate{}, false, fmt.Errorf("model %q requires an explicit official price tier", model)
	}
	for _, candidate := range matches {
		if strings.ToLower(candidate.Tier) == tier {
			return candidate, true, nil
		}
	}
	return ModelPriceRate{}, false, fmt.Errorf("model %q has no official price tier %q in the frozen catalog", model, tier)
}

func (catalog OfficialModelPriceCatalog) ResolveKey(rateKey string) (ModelPriceRate, error) {
	if err := catalog.Validate(); err != nil {
		return ModelPriceRate{}, err
	}
	rateKey = strings.TrimSpace(rateKey)
	for _, rate := range catalog.Rates {
		if rate.Key == rateKey {
			return rate, nil
		}
	}
	return ModelPriceRate{}, fmt.Errorf("official model price rate %q is not in the frozen catalog", rateKey)
}
