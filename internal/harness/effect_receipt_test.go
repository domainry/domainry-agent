package harness

import (
	"encoding/json"
	"testing"
)

func TestEffectReceiptFreezesMetadataAndRoundTrips(t *testing.T) {
	result := kernelTestInput(t, "test.receipt-result", map[string]any{"id": "record-1"})
	usageEvidence := kernelTestInput(t, "test.receipt-usage", map[string]any{"units": 7})
	usage, err := NewEffectUsage(EffectUsageSpec{CostUnits: 7, Evidence: &usageEvidence})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := NewEffectReceipt(EffectReceiptSpec{
		Result: result, ProviderOperation: "operation-1", IdempotencyReceipt: "idempotency-1", ExternalVersion: "version-3", Usage: &usage,
	})
	if err != nil {
		t.Fatal(err)
	}
	result.payload[0] = '['
	usageEvidence.payload[0] = '['
	if !receipt.Valid() || receipt.ProviderOperationID() != "operation-1" || receipt.IdempotencyReceipt() != "idempotency-1" || receipt.ExternalVersion() != "version-3" || receipt.Usage() == nil || !receipt.Result().Valid() {
		t.Fatalf("receipt=%+v", receipt)
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	var decoded EffectReceipt
	if err = json.Unmarshal(raw, &decoded); err != nil || !receipt.Equal(decoded) {
		t.Fatalf("decoded=%+v err=%v", decoded, err)
	}
	copyResult := decoded.Result()
	copyResult.payload[0] = '['
	if !decoded.Result().Valid() {
		t.Fatal("receipt exposed mutable result bytes")
	}
}
