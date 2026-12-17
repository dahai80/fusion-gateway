package cluster

import (
    "context"
    "net/http"
    "net/http/httptest"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// #868: the gateway must decode the payload fusion-multi-nodes actually
// emits (master_server._node_to_resp), not a synthetic gateway-owned shape.
func TestMasterClientListNodesDecodesRealProducerPayload(t *testing.T) {
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if r.URL.Path != "/api/nodes" {
            http.NotFound(w, r)
            return
        }
        w.Header().Set("Content-Type", "application/json")
        _, _ = w.Write([]byte(`{
            "total": 2,
            "online": 1,
            "cluster_view": "leader",
            "partitioned": false,
            "epoch": 7,
            "leader_id": "master-1",
            "is_leader": true,
            "nodes": [
                {
                    "node_id": "node-a",
                    "hostname": "macstudio-1",
                    "ip_address": "192.168.1.10",
                    "port": 11458,
                    "status": "online",
                    "role": "worker",
                    "total_memory_gb": 512.0,
                    "available_memory_gb": 384.5,
                    "cpu_cores": 24,
                    "gpu_cores": 76,
                    "device_model": "Apple M3 Ultra",
                    "uma_size_gb": 512.0,
                    "active_tasks": 2,
                    "max_tasks": 4,
                    "score": 87.5,
                    "last_heartbeat": 1734000000.0,
                    "draining": false,
                    "supervisor_available": true,
                    "drivers": ["mlx"],
                    "resident": false
                },
                {
                    "node_id": "node-b",
                    "hostname": "macmini-2",
                    "ip_address": "192.168.1.11",
                    "port": 11458,
                    "status": "online",
                    "role": "worker",
                    "total_memory_gb": 64.0,
                    "available_memory_gb": 16.0,
                    "cpu_cores": 12,
                    "gpu_cores": 38,
                    "device_model": "Apple M2 Pro",
                    "active_tasks": 0,
                    "max_tasks": 4,
                    "score": 40.0,
                    "draining": true
                }
            ]
        }`))
    }))
    defer srv.Close()

    client := NewMasterClient(config.ClusterMasterConfig{Address: srv.URL})
    resp, err := client.ListNodes(context.Background())
    if err != nil {
        t.Fatalf("ListNodes failed: %v", err)
    }
    if resp.Total != 2 || resp.Online != 1 {
        t.Fatalf("total/online = %d/%d, want 2/1", resp.Total, resp.Online)
    }
    if len(resp.Nodes) != 2 {
        t.Fatalf("nodes = %d, want 2", len(resp.Nodes))
    }

    a := resp.Nodes[0]
    if a.NodeID != "node-a" || a.Hostname != "macstudio-1" {
        t.Fatalf("node identity = %s/%s, want node-a/macstudio-1", a.NodeID, a.Hostname)
    }
    if a.IPAddress != "192.168.1.10" || a.Port != 11458 {
        t.Fatalf("node endpoint = %s:%d, want 192.168.1.10:11458", a.IPAddress, a.Port)
    }
    if a.Status != "online" {
        t.Fatalf("status = %q, want online", a.Status)
    }
    if a.TotalMemoryGB != 512.0 || a.AvailableMemoryGB != 384.5 {
        t.Fatalf("memory = %v/%v, want 512/384.5", a.TotalMemoryGB, a.AvailableMemoryGB)
    }
    if a.ActiveTasks != 2 || a.MaxTasks != 4 {
        t.Fatalf("tasks = %d/%d, want 2/4", a.ActiveTasks, a.MaxTasks)
    }
    if a.Draining {
        t.Fatal("node-a draining = true, want false")
    }
    if a.DeviceModel != "Apple M3 Ultra" {
        t.Fatalf("device_model = %q, want Apple M3 Ultra", a.DeviceModel)
    }

    b := resp.Nodes[1]
    if !b.Draining {
        t.Fatal("node-b draining = false, want true")
    }
}

// #868: /api/routing/summary emits node_count/avg_score/strategy (load_metrics.
// get_cluster_load_summary), not total_nodes/avg_load/total_tasks.
func TestMasterClientRoutingSummaryDecodesRealProducerPayload(t *testing.T) {
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if r.URL.Path != "/api/routing/summary" {
            http.NotFound(w, r)
            return
        }
        w.Header().Set("Content-Type", "application/json")
        _, _ = w.Write([]byte(`{
            "node_count": 3,
            "strategy": "balanced",
            "avg_score": 62.25,
            "min_score": 40.0,
            "max_score": 88.5,
            "avg_uma_used": 0.41,
            "avg_cpu_percent": 33.5,
            "avg_queue_len": 1.25,
            "avg_net_rtt_ms": 2.5
        }`))
    }))
    defer srv.Close()

    client := NewMasterClient(config.ClusterMasterConfig{Address: srv.URL})
    summary, err := client.RoutingSummary(context.Background())
    if err != nil {
        t.Fatalf("RoutingSummary failed: %v", err)
    }
    if summary.Strategy != "balanced" {
        t.Fatalf("strategy = %q, want balanced", summary.Strategy)
    }
    if summary.NodeCount != 3 {
        t.Fatalf("node_count = %d, want 3", summary.NodeCount)
    }
    if summary.AvgScore != 62.25 {
        t.Fatalf("avg_score = %v, want 62.25", summary.AvgScore)
    }
}
