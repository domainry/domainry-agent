package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
)

var ErrEffectPriceInvalid = errors.New("effect price snapshot invalid")

const EffectPriceVersion uint32 = 1

type EffectPriceSpec struct {
	Currency                   string
	InputMicrosPerMillion      int64
	OutputMicrosPerMillion     int64
	CacheReadMicrosPerMillion  int64
	CacheWriteMicrosPerMillion int64
	BasisDigest                Digest
	UpdatedAtUnixMilli         int64
}

type effectPriceWire struct {
	Version                    uint32 `json:"version"`
	Digest                     Digest `json:"digest"`
	Currency                   string `json:"currency"`
	InputMicrosPerMillion      int64  `json:"input_micros_per_million"`
	OutputMicrosPerMillion     int64  `json:"output_micros_per_million"`
	CacheReadMicrosPerMillion  int64  `json:"cache_read_micros_per_million"`
	CacheWriteMicrosPerMillion int64  `json:"cache_write_micros_per_million"`
	BasisDigest                Digest `json:"basis_digest"`
	UpdatedAtUnixMilli         int64  `json:"updated_at_unix_milli"`
}

type effectPriceDigestWire struct {
	Version                    uint32 `json:"version"`
	Currency                   string `json:"currency"`
	InputMicrosPerMillion      int64  `json:"input_micros_per_million"`
	OutputMicrosPerMillion     int64  `json:"output_micros_per_million"`
	CacheReadMicrosPerMillion  int64  `json:"cache_read_micros_per_million"`
	CacheWriteMicrosPerMillion int64  `json:"cache_write_micros_per_million"`
	BasisDigest                Digest `json:"basis_digest"`
	UpdatedAtUnixMilli         int64  `json:"updated_at_unix_milli"`
}

// EffectPriceSnapshot freezes the exact integer tariff used to derive cache
// economics from one immutable Effect usage receipt. It contains no provider
// credential or endpoint.
type EffectPriceSnapshot struct {
	version                    uint32
	digest                     Digest
	currency                   string
	inputMicrosPerMillion      int64
	outputMicrosPerMillion     int64
	cacheReadMicrosPerMillion  int64
	cacheWriteMicrosPerMillion int64
	basisDigest                Digest
	updatedAtUnixMilli         int64
}

func NewEffectPriceSnapshot(spec EffectPriceSpec) (EffectPriceSnapshot, error) {
	value := EffectPriceSnapshot{
		version: EffectPriceVersion, currency: strings.ToUpper(strings.TrimSpace(spec.Currency)),
		inputMicrosPerMillion: spec.InputMicrosPerMillion, outputMicrosPerMillion: spec.OutputMicrosPerMillion,
		cacheReadMicrosPerMillion: spec.CacheReadMicrosPerMillion, cacheWriteMicrosPerMillion: spec.CacheWriteMicrosPerMillion,
		basisDigest: spec.BasisDigest, updatedAtUnixMilli: spec.UpdatedAtUnixMilli,
	}
	digest, err := value.expectedDigest()
	if err != nil {
		return EffectPriceSnapshot{}, err
	}
	value.digest = digest
	if !value.Valid() {
		return EffectPriceSnapshot{}, ErrEffectPriceInvalid
	}
	return value, nil
}

func (price EffectPriceSnapshot) Version() uint32               { return price.version }
func (price EffectPriceSnapshot) Digest() Digest                { return price.digest }
func (price EffectPriceSnapshot) Currency() string              { return price.currency }
func (price EffectPriceSnapshot) InputMicrosPerMillion() int64  { return price.inputMicrosPerMillion }
func (price EffectPriceSnapshot) OutputMicrosPerMillion() int64 { return price.outputMicrosPerMillion }
func (price EffectPriceSnapshot) CacheReadMicrosPerMillion() int64 {
	return price.cacheReadMicrosPerMillion
}
func (price EffectPriceSnapshot) CacheWriteMicrosPerMillion() int64 {
	return price.cacheWriteMicrosPerMillion
}
func (price EffectPriceSnapshot) BasisDigest() Digest                  { return price.basisDigest }
func (price EffectPriceSnapshot) UpdatedAtUnixMilli() int64            { return price.updatedAtUnixMilli }
func (price EffectPriceSnapshot) Equal(other EffectPriceSnapshot) bool { return price == other }

func (price EffectPriceSnapshot) Valid() bool {
	if price.version != EffectPriceVersion || !price.digest.Valid() || !stableSnapshotText(price.currency, 16) || price.currency != strings.ToUpper(price.currency) || !price.basisDigest.Valid() || price.updatedAtUnixMilli <= 0 {
		return false
	}
	for _, rate := range []int64{price.inputMicrosPerMillion, price.outputMicrosPerMillion, price.cacheReadMicrosPerMillion, price.cacheWriteMicrosPerMillion} {
		if rate < 0 {
			return false
		}
	}
	expected, err := price.expectedDigest()
	return err == nil && expected == price.digest
}

func (price EffectPriceSnapshot) expectedDigest() (Digest, error) {
	raw, err := json.Marshal(effectPriceDigestWire{
		Version: price.version, Currency: price.currency,
		InputMicrosPerMillion: price.inputMicrosPerMillion, OutputMicrosPerMillion: price.outputMicrosPerMillion,
		CacheReadMicrosPerMillion: price.cacheReadMicrosPerMillion, CacheWriteMicrosPerMillion: price.cacheWriteMicrosPerMillion,
		BasisDigest: price.basisDigest, UpdatedAtUnixMilli: price.updatedAtUnixMilli,
	})
	if err != nil {
		return "", fmt.Errorf("%w: encode digest: %w", ErrEffectPriceInvalid, err)
	}
	return NewDigest(raw), nil
}

func (price EffectPriceSnapshot) MarshalJSON() ([]byte, error) {
	if !price.Valid() {
		return nil, ErrEffectPriceInvalid
	}
	return json.Marshal(effectPriceWire{
		Version: price.version, Digest: price.digest, Currency: price.currency,
		InputMicrosPerMillion: price.inputMicrosPerMillion, OutputMicrosPerMillion: price.outputMicrosPerMillion,
		CacheReadMicrosPerMillion: price.cacheReadMicrosPerMillion, CacheWriteMicrosPerMillion: price.cacheWriteMicrosPerMillion,
		BasisDigest: price.basisDigest, UpdatedAtUnixMilli: price.updatedAtUnixMilli,
	})
}

func (price *EffectPriceSnapshot) UnmarshalJSON(raw []byte) error {
	if price == nil {
		return ErrEffectPriceInvalid
	}
	var wire effectPriceWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode: %w", ErrEffectPriceInvalid, err)
	}
	value, err := NewEffectPriceSnapshot(EffectPriceSpec{
		Currency: wire.Currency, InputMicrosPerMillion: wire.InputMicrosPerMillion, OutputMicrosPerMillion: wire.OutputMicrosPerMillion,
		CacheReadMicrosPerMillion: wire.CacheReadMicrosPerMillion, CacheWriteMicrosPerMillion: wire.CacheWriteMicrosPerMillion,
		BasisDigest: wire.BasisDigest, UpdatedAtUnixMilli: wire.UpdatedAtUnixMilli,
	})
	if err != nil || value.version != wire.Version || value.digest != wire.Digest {
		return errors.Join(ErrEffectPriceInvalid, err)
	}
	*price = value
	return nil
}

type EffectCacheCost struct {
	UncachedInputMicros int64
	ActualInputMicros   int64
	CacheWriteMicros    int64
	NetSavingsMicros    int64
}

func (price EffectPriceSnapshot) CacheCost(inputTokens, cacheReadTokens, cacheWriteTokens int64) (EffectCacheCost, error) {
	if !price.Valid() || inputTokens < 0 || cacheReadTokens < 0 || cacheWriteTokens < 0 || cacheReadTokens > inputTokens {
		return EffectCacheCost{}, ErrEffectPriceInvalid
	}
	uncached, err := effectTokenCost(inputTokens, price.inputMicrosPerMillion)
	if err != nil {
		return EffectCacheCost{}, err
	}
	miss, err := effectTokenCost(inputTokens-cacheReadTokens, price.inputMicrosPerMillion)
	if err != nil {
		return EffectCacheCost{}, err
	}
	read, err := effectTokenCost(cacheReadTokens, price.cacheReadMicrosPerMillion)
	if err != nil || miss > math.MaxInt64-read {
		return EffectCacheCost{}, errors.Join(ErrEffectPriceInvalid, err)
	}
	write, err := effectTokenCost(cacheWriteTokens, price.cacheWriteMicrosPerMillion)
	if err != nil || miss+read > math.MaxInt64-write {
		return EffectCacheCost{}, errors.Join(ErrEffectPriceInvalid, err)
	}
	actual := miss + read
	return EffectCacheCost{UncachedInputMicros: uncached, ActualInputMicros: actual, CacheWriteMicros: write, NetSavingsMicros: uncached - actual - write}, nil
}

func effectTokenCost(tokens, microsPerMillion int64) (int64, error) {
	if tokens < 0 || microsPerMillion < 0 || tokens > 0 && microsPerMillion > 0 && tokens > (math.MaxInt64-999_999)/microsPerMillion {
		return 0, ErrEffectPriceInvalid
	}
	if tokens == 0 || microsPerMillion == 0 {
		return 0, nil
	}
	return (tokens*microsPerMillion + 999_999) / 1_000_000, nil
}

func cloneOptionalEffectPrice(value *EffectPriceSnapshot) *EffectPriceSnapshot {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}
