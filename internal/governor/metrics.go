package governor

import (
    "github.com/fusion-gateway/fusion-gateway/internal/observability"
)

// observabilitySetTier publishes the tier gauge (var so the package does
// not import prometheus in tests).
var observabilitySetTier = observability.SetGovernorTier
