package harness

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestEffectPriceSnapshotFreezesTariffAndCalculatesCacheSavings(t *testing.T) {
	price, err := NewEffectPriceSnapshot(EffectPriceSpec{
		Currency: "usd", InputMicrosPerMillion: 2_000_000, OutputMicrosPerMillion: 4_000_000,
		CacheReadMicrosPerMillion: 500_000, CacheWriteMicrosPerMillion: 3_000_000,
		BasisDigest: NewDigest([]byte("provider-price-v1")), UpdatedAtUnixMilli: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	cost, err := price.CacheCost(100, 80, 10)
	if err != nil {
		t.Fatal(err)
	}
	if price.Currency() != "USD" || cost.UncachedInputMicros != 200 || cost.ActualInputMicros != 80 || cost.CacheWriteMicros != 30 || cost.NetSavingsMicros != 90 {
		t.Fatalf("Effect price=%+v cost=%+v", price, cost)
	}
	raw, err := json.Marshal(price)
	if err != nil {
		t.Fatal(err)
	}
	var restored EffectPriceSnapshot
	if err = json.Unmarshal(raw, &restored); err != nil || !restored.Equal(price) {
		t.Fatalf("restore Effect price=%+v err=%v", restored, err)
	}
	var wire map[string]any
	if err = json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	wire["cache_read_micros_per_million"] = float64(1)
	tampered, _ := json.Marshal(wire)
	if err = json.Unmarshal(tampered, &restored); !errors.Is(err, ErrEffectPriceInvalid) {
		t.Fatalf("tampered Effect price error=%v", err)
	}
}

func TestEffectPriceSnapshotRejectsInvalidTokensAndOverflow(t *testing.T) {
	price, err := NewEffectPriceSnapshot(EffectPriceSpec{Currency: "USD", InputMicrosPerMillion: 4, BasisDigest: NewDigest([]byte("price")), UpdatedAtUnixMilli: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = price.CacheCost(1, 2, 0); !errors.Is(err, ErrEffectPriceInvalid) {
		t.Fatalf("invalid cache token error=%v", err)
	}
	if _, err = price.CacheCost(1<<62, 0, 0); !errors.Is(err, ErrEffectPriceInvalid) {
		t.Fatalf("overflow cache cost error=%v", err)
	}
}
