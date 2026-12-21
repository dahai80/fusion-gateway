package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"github.com/fusion-gateway/fusion-gateway/internal/config"
)

func masterTestNode(t *testing.T, nodeID, address string) MasterNodeInfo {
	t.Helper()
	parsed, err := url.Parse(address)
	if err != nil {
		t.Fatalf("parse node address: %v", err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatalf("parse node port: %v", err)
	}
	return MasterNodeInfo{
		NodeID:            nodeID,
		IPAddress:         parsed.Hostname(),
		Port:              port,
		DeviceModel:       "M2",
		TotalMemoryGB:     32,
		AvailableMemoryGB: 32,
		Status:            "online",
	}
}

func TestMasterClientProducerNodeContract(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/nodes" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
            "total": 1,
            "online": 1,
            "nodes": [{
                "node_id": "worker-1",
                "hostname": "studio.local",
                "ip_address": "192.168.1.20",
                "port": 11453,
                "status": "online",
                "role": "worker",
                "total_memory_gb": 64,
                "available_memory_gb": 40.5,
                "cpu_cores": 16,
                "gpu_cores": 48,
                "device_model": "Mac Studio",
                "uma_size_gb": 64,
                "active_tasks": 3,
                "max_tasks": 8,
                "score": 0.72,
                "last_heartbeat": 1765968000.5,
                "draining": false,
                "supervisor_available": true,
                "drivers": {"fusion-mlx": "1.2.3"},
                "resident": ["qwen3"]
            }],
            "cluster_view": {"epoch": 7},
            "partitioned": false,
            "epoch": 7,
            "leader_id": "master-1",
            "is_leader": true
        }`))
	}))
	defer srv.Close()

	client := NewMasterClient(config.ClusterMasterConfig{Address: srv.URL})
	response, err := client.ListNodes(context.Background())
	if err != nil {
		t.Fatalf("ListNodes failed: %v", err)
	}
	if len(response.Nodes) != 1 {
		t.Fatalf("expected one node, got %d", len(response.Nodes))
	}
	node := response.Nodes[0]
	if node.IPAddress != "192.168.1.20" || node.Port != 11453 {
		t.Fatalf("producer address not decoded: %#v", node)
	}
	if node.TotalMemoryGB != 64 || node.AvailableMemoryGB != 40.5 {
		t.Fatalf("producer memory not decoded: %#v", node)
	}
	if node.DeviceModel != "Mac Studio" || node.GPUCores != 48 {
		t.Fatalf("producer hardware not decoded: %#v", node)
	}
	if node.ActiveTasks != 3 || node.MaxTasks != 8 || node.Score != 0.72 {
		t.Fatalf("producer load not decoded: %#v", node)
	}
	if !node.SupervisorAvailable || len(node.Resident) != 1 || node.Resident[0] != "qwen3" {
		t.Fatalf("producer capabilities not decoded: %#v", node)
	}
}

func TestMasterClientProducerRoutingSummaryContract(t *testing.T) {
	tests := []struct {
		name     string
		payload  string
		validate func(*testing.T, *MasterRoutingSummary)
	}{
		{
			name: "populated",
			payload: `{
                "strategy": "balanced",
                "node_count": 2,
                "avg_score": 0.65,
                "min_score": 0.4,
                "max_score": 0.9,
                "avg_uma_used": 0.35,
                "avg_cpu_percent": 42.5,
                "avg_queue_len": 1.5,
                "avg_net_rtt_ms": 8.25
            }`,
			validate: func(t *testing.T, summary *MasterRoutingSummary) {
				if summary.Strategy != "balanced" || summary.NodeCount != 2 {
					t.Fatalf("producer summary identity not decoded: %#v", summary)
				}
				if summary.AvgScore != 0.65 || summary.MinScore != 0.4 || summary.MaxScore != 0.9 {
					t.Fatalf("producer scores not decoded: %#v", summary)
				}
				if summary.AvgUMAUsed != 0.35 || summary.AvgCPUPercent != 42.5 || summary.AvgQueueLen != 1.5 || summary.AvgNetRTTMs != 8.25 {
					t.Fatalf("producer load metrics not decoded: %#v", summary)
				}
			},
		},
		{
			name:    "empty",
			payload: `{"node_count": 0, "avg_score": 0.0}`,
			validate: func(t *testing.T, summary *MasterRoutingSummary) {
				if summary.NodeCount != 0 || summary.AvgScore != 0 || summary.Strategy != "" {
					t.Fatalf("empty producer summary changed meaning: %#v", summary)
				}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(test.payload))
			}))
			defer srv.Close()
			client := NewMasterClient(config.ClusterMasterConfig{Address: srv.URL})
			summary, err := client.RoutingSummary(context.Background())
			if err != nil {
				t.Fatalf("RoutingSummary failed: %v", err)
			}
			test.validate(t, summary)
		})
	}
}

func TestDiscoveryProducerNodeMappingAndDraining(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parsed, err := url.Parse(srv.URL)
		if err != nil {
			t.Errorf("parse test URL: %v", err)
			return
		}
		port, err := strconv.Atoi(parsed.Port())
		if err != nil {
			t.Errorf("parse test port: %v", err)
			return
		}
		switch r.URL.Path {
		case "/api/nodes":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{
                "total": 2,
                "online": 2,
                "nodes": [
                    {
                        "node_id": "ready",
                        "hostname": "ready.local",
                        "ip_address": %q,
                        "port": %d,
                        "status": "online",
                        "role": "worker",
                        "total_memory_gb": 64,
                        "available_memory_gb": 32,
                        "cpu_cores": 16,
                        "gpu_cores": 48,
                        "device_model": "Mac Studio",
                        "uma_size_gb": 64,
                        "active_tasks": 4,
                        "max_tasks": 8,
                        "score": 0.5,
                        "last_heartbeat": 1765968000.5,
                        "draining": false,
                        "supervisor_available": true,
                        "drivers": {},
                        "resident": []
                    },
                    {
                        "node_id": "draining",
                        "hostname": "draining.local",
                        "ip_address": %q,
                        "port": %d,
                        "status": "online",
                        "role": "worker",
                        "total_memory_gb": 64,
                        "available_memory_gb": 64,
                        "cpu_cores": 16,
                        "gpu_cores": 48,
                        "device_model": "Mac Studio",
                        "uma_size_gb": 64,
                        "active_tasks": 0,
                        "max_tasks": 8,
                        "score": 1.0,
                        "last_heartbeat": 1765968000.5,
                        "draining": true,
                        "supervisor_available": true,
                        "drivers": {},
                        "resident": []
                    }
                ]
            }`, parsed.Hostname(), port, parsed.Hostname(), port)
		case "/v1/models":
			_ = json.NewEncoder(w).Encode([]map[string]string{{"id": "qwen3"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	discovery := NewDiscovery(config.ClusterConfig{
		Enabled: true,
		Mode:    config.ClusterModeMaster,
		Master:  config.ClusterMasterConfig{Address: srv.URL},
	})
	discovery.syncFromMaster()

	ready, ok := discovery.GetNode("ready")
	if !ok {
		t.Fatal("ready producer node missing")
	}
	if ready.Address != srv.URL {
		t.Fatalf("expected derived address %q, got %q", srv.URL, ready.Address)
	}
	if ready.GPU != "Mac Studio" || ready.MemoryGB != 64 {
		t.Fatalf("producer hardware mapping failed: %#v", ready)
	}
	metrics := ready.RemoteMetrics()
	if metrics.MemoryUsedRatio != 0.5 || metrics.QueueDepth != 4 {
		t.Fatalf("producer load mapping failed: %#v", metrics)
	}
	if ready.State() != NodeStateHealthy {
		t.Fatalf("ready node should be healthy, got %s", ready.State())
	}
	draining, ok := discovery.GetNode("draining")
	if !ok {
		t.Fatal("draining producer node missing")
	}
	if draining.State() == NodeStateHealthy || draining.selectable() {
		t.Fatalf("online draining node must not be routable: state=%s selectable=%v", draining.State(), draining.selectable())
	}
	if discovery.HealthyNodes() != 1 {
		t.Fatalf("expected exactly one healthy node, got %d", discovery.HealthyNodes())
	}
}
