package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var ErrEffectReceiptInvalid = errors.New("effect receipt invalid")

type EffectReceiptSpec struct {
	Result             InputSnapshot
	ProviderOperation  string
	IdempotencyReceipt string
	ExternalVersion    string
	Usage              *EffectUsage
}

type EffectReceipt struct {
	result             InputSnapshot
	providerOperation  string
	idempotencyReceipt string
	externalVersion    string
	usage              *EffectUsage
}

type effectReceiptWire struct {
	Result             InputSnapshot `json:"result"`
	ProviderOperation  string        `json:"provider_operation_id,omitempty"`
	IdempotencyReceipt string        `json:"idempotency_receipt,omitempty"`
	ExternalVersion    string        `json:"external_version,omitempty"`
	Usage              *EffectUsage  `json:"usage,omitempty"`
}

func NewEffectReceipt(spec EffectReceiptSpec) (EffectReceipt, error) {
	receipt := EffectReceipt{
		result: spec.Result.Clone(), providerOperation: strings.TrimSpace(spec.ProviderOperation),
		idempotencyReceipt: strings.TrimSpace(spec.IdempotencyReceipt), externalVersion: strings.TrimSpace(spec.ExternalVersion),
		usage: cloneOptionalEffectUsage(spec.Usage),
	}
	if !receipt.Valid() {
		return EffectReceipt{}, ErrEffectReceiptInvalid
	}
	return receipt, nil
}

func (receipt EffectReceipt) Result() InputSnapshot       { return receipt.result.Clone() }
func (receipt EffectReceipt) ProviderOperationID() string { return receipt.providerOperation }
func (receipt EffectReceipt) IdempotencyReceipt() string  { return receipt.idempotencyReceipt }
func (receipt EffectReceipt) ExternalVersion() string     { return receipt.externalVersion }
func (receipt EffectReceipt) Usage() *EffectUsage         { return cloneOptionalEffectUsage(receipt.usage) }

func (receipt EffectReceipt) Valid() bool {
	return receipt.result.Valid() && validOptionalReceiptText(receipt.providerOperation, 255) && validOptionalReceiptText(receipt.idempotencyReceipt, 255) &&
		validOptionalReceiptText(receipt.externalVersion, 255) && (receipt.usage == nil || receipt.usage.Valid())
}

func (receipt EffectReceipt) Clone() EffectReceipt {
	receipt.result = receipt.result.Clone()
	receipt.usage = cloneOptionalEffectUsage(receipt.usage)
	return receipt
}

func (receipt EffectReceipt) Equal(other EffectReceipt) bool {
	if !receipt.Valid() || !other.Valid() || receipt.result.Digest() != other.result.Digest() || receipt.result.Contract() != other.result.Contract() || receipt.result.Version() != other.result.Version() ||
		receipt.providerOperation != other.providerOperation || receipt.idempotencyReceipt != other.idempotencyReceipt || receipt.externalVersion != other.externalVersion {
		return false
	}
	if receipt.usage == nil || other.usage == nil {
		return receipt.usage == nil && other.usage == nil
	}
	return receipt.usage.Equal(*other.usage)
}

func (receipt EffectReceipt) MarshalJSON() ([]byte, error) {
	if !receipt.Valid() {
		return nil, ErrEffectReceiptInvalid
	}
	return json.Marshal(effectReceiptWire{
		Result: receipt.Result(), ProviderOperation: receipt.providerOperation, IdempotencyReceipt: receipt.idempotencyReceipt,
		ExternalVersion: receipt.externalVersion, Usage: receipt.Usage(),
	})
}

func (receipt *EffectReceipt) UnmarshalJSON(raw []byte) error {
	if receipt == nil {
		return ErrEffectReceiptInvalid
	}
	var wire effectReceiptWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode: %w", ErrEffectReceiptInvalid, err)
	}
	value, err := NewEffectReceipt(EffectReceiptSpec{
		Result: wire.Result, ProviderOperation: wire.ProviderOperation, IdempotencyReceipt: wire.IdempotencyReceipt,
		ExternalVersion: wire.ExternalVersion, Usage: wire.Usage,
	})
	if err != nil {
		return err
	}
	*receipt = value
	return nil
}

func validOptionalReceiptText(value string, limit int) bool {
	return value == "" || stableSnapshotText(value, limit)
}

func cloneOptionalEffectReceipt(receipt *EffectReceipt) *EffectReceipt {
	if receipt == nil {
		return nil
	}
	cloned := receipt.Clone()
	return &cloned
}
