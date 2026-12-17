package cluster

import (
	"testing"

	"github.com/fusion-gateway/fusion-gateway/internal/config"
)

func TestClusterSelectorAdapterMasterDelegation(t *testing.T) {
	tests := []struct {
		name     string
		mode     config.ClusterMode
		master   config.ClusterMasterConfig
		expected bool
	}{
		{
			name:     "default master mode delegates",
			mode:     config.ClusterModeMaster,
			master:   config.ClusterMasterConfig{Address: "http://127.0.0.1:11452"},
			expected: true,
		},
		{
			name:     "local strategy opt out selects a node",
			mode:     config.ClusterModeMaster,
			master:   config.ClusterMasterConfig{Address: "http://127.0.0.1:11452", IgnoreMasterStrategy: true},
			expected: false,
		},
		{
			name:     "master without an endpoint cannot delegate",
			mode:     config.ClusterModeMaster,
			master:   config.ClusterMasterConfig{},
			expected: false,
		},
		{
			name:     "standalone mode selects a node",
			mode:     config.ClusterModeStandalone,
			master:   config.ClusterMasterConfig{},
			expected: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			discovery := NewDiscovery(config.ClusterConfig{Enabled: true, Mode: tt.mode, Master: tt.master})
			selector := NewClusterSelectorAdapter(discovery)
			if got := selector.MasterDelegated(); got != tt.expected {
				t.Fatalf("MasterDelegated() = %v, want %v", got, tt.expected)
			}
		})
	}
}
