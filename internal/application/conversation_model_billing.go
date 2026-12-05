package application

import (
	"fmt"
	"strings"
	"time"

	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

// ConversationModelBillingPrice is the deployment-owned exact tariff used
// for provider-cache accounting. Integer micro-currency rates are deliberately
// separate from the SDK's float discovery estimate and are frozen into every
// dispatched Model Effect.
type ConversationModelBillingPrice struct {
	Currency                   string
	InputMicrosPerMillion      int64
	OutputMicrosPerMillion     int64
	CacheReadMicrosPerMillion  int64
	CacheWriteMicrosPerMillion int64
	Basis                      string
	UpdatedAt                  time.Time
}

func (price ConversationModelBillingPrice) compile() (*agentharness.EffectPriceSnapshot, error) {
	basis := strings.TrimSpace(price.Basis)
	if basis == "" || len(basis) > 512 || price.UpdatedAt.IsZero() {
		return nil, fmt.Errorf("invalid billing price identity")
	}
	value, err := agentharness.NewEffectPriceSnapshot(agentharness.EffectPriceSpec{
		Currency: price.Currency, InputMicrosPerMillion: price.InputMicrosPerMillion, OutputMicrosPerMillion: price.OutputMicrosPerMillion,
		CacheReadMicrosPerMillion: price.CacheReadMicrosPerMillion, CacheWriteMicrosPerMillion: price.CacheWriteMicrosPerMillion,
		BasisDigest: agentharness.NewDigest([]byte(basis)), UpdatedAtUnixMilli: price.UpdatedAt.UTC().UnixMilli(),
	})
	if err != nil {
		return nil, fmt.Errorf("compile billing price: %w", err)
	}
	return &value, nil
}
