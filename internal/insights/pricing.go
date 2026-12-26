// Read-time model pricing (#564): pricing.model_pricing maps model-name
// prefixes to USD-per-Mtok rates; insights exposes current-price estimates
// separately from recorded settlement cost. The Service keeps an atomic
// snapshot updated on startup and hot reload.
package insights

import (
	"log/slog"

	"github.com/fusion-gateway/fusion-gateway/internal/config"
)

// ModelPrice mirrors config.ModelPrice for the query layer.
type ModelPrice = config.ModelPrice

// pricingSnapshot is the atomic holder on Service (nil map = no pricing).
type pricingSnapshot struct {
	table map[string]ModelPrice
}

// priceFor returns the longest-prefix pricing entry for a model name. An
// empty table or unmatched model reports ok=false.
func priceFor(table map[string]ModelPrice, model string) (ModelPrice, bool) {
	best, bestLen := ModelPrice{}, -1
	for prefix, p := range table {
		if len(prefix) > bestLen && len(prefix) > 0 && len(model) >= len(prefix) && model[:len(prefix)] == prefix {
			best, bestLen = p, len(prefix)
		}
	}
	if bestLen < 0 {
		return ModelPrice{}, false
	}
	return best, true
}

// SetPricing swaps the pricing table (startup + config hot reload).
func (s *Service) SetPricing(table map[string]ModelPrice) {
	s.pricing.Store(&pricingSnapshot{table: table})
	if len(table) == 0 {
		slog.Info("insights pricing cleared: current-price estimates unavailable")
		return
	}
	slog.Info("insights pricing applied", "models", len(table))
}

// pricingTable reads the current snapshot.
func (s *Service) pricingTable() map[string]ModelPrice {
	if snap := s.pricing.Load(); snap != nil {
		return snap.table
	}
	return nil
}
