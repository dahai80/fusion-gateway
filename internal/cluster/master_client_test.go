package cluster

import (
    "context"
    "encoding/json"
    "io"
    "math"
    "net/http"
    "net/http/httptest"
    "strings"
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
                    "drivers": {"mlx": "1.0"},
                    "resident": ["qwen3"]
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

func TestMasterClient_ListNodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/nodes" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("missing auth header")
		}
		resp := MasterNodesResponse{
			Total:  2,
			Online: 2,
			Nodes: []MasterNodeInfo{
				{NodeID: "node-1", IPAddress: "10.0.0.1", Port: 8100, DeviceModel: "M2", TotalMemoryGB: 16, AvailableMemoryGB: 16, Status: "online"},
				{NodeID: "node-2", IPAddress: "10.0.0.2", Port: 8100, DeviceModel: "M2Ultra", TotalMemoryGB: 128, AvailableMemoryGB: 128, Status: "online"},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	mc := NewMasterClient(config.ClusterMasterConfig{
		Address:     srv.URL,
		SharedToken: "test-token",
	})

	resp, err := mc.ListNodes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if resp.Total != 2 || resp.Online != 2 {
		t.Errorf("expected total=2 online=2, got total=%d online=%d", resp.Total, resp.Online)
	}
	if len(resp.Nodes) != 2 {
		t.Fatalf("expected 2 nodes, got %d", len(resp.Nodes))
	}
}

func TestMasterClient_ListNodes_Non200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "internal error")
	}))
	defer srv.Close()

	mc := NewMasterClient(config.ClusterMasterConfig{Address: srv.URL})
	_, err := mc.ListNodes(context.Background())
	if err == nil {
		t.Fatal("expected error on non-200")
	}
	if !strings.Contains(err.Error(), "status 500") {
		t.Errorf("error should mention status 500: %v", err)
	}
}

func TestMasterClient_ListNodes_DecodeError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "not json")
	}))
	defer srv.Close()

	mc := NewMasterClient(config.ClusterMasterConfig{Address: srv.URL})
	_, err := mc.ListNodes(context.Background())
	if err == nil {
		t.Fatal("expected decode error")
	}
}

func TestMasterClient_ListNodes_ConnectionFailed(t *testing.T) {
	mc := NewMasterClient(config.ClusterMasterConfig{Address: "http://127.0.0.1:1"})
	mc.client.Timeout = 1e9
	_, err := mc.ListNodes(context.Background())
	if err == nil {
		t.Fatal("expected connection error")
	}
}

func TestMasterClient_GetNode_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expected := "/api/nodes/worker-1"
		if r.URL.Path != expected {
			t.Errorf("expected path %s, got %s", expected, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer my-token" {
			t.Errorf("missing auth header")
		}
		node := MasterNodeInfo{
			NodeID:            "worker-1",
			IPAddress:         "10.0.0.1",
			Port:              8100,
			DeviceModel:       "M2",
			TotalMemoryGB:     32,
			AvailableMemoryGB: 19.2,
			Status:            "online",
			ActiveTasks:       3,
		}
		_ = json.NewEncoder(w).Encode(node)
	}))
	defer srv.Close()

	mc := NewMasterClient(config.ClusterMasterConfig{
		Address:     srv.URL,
		SharedToken: "my-token",
	})

	node, err := mc.GetNode(context.Background(), "worker-1")
	if err != nil {
		t.Fatal(err)
	}
	if node.NodeID != "worker-1" {
		t.Errorf("expected worker-1, got %s", node.NodeID)
	}
	if node.TotalMemoryGB != 32 {
		t.Errorf("expected 32 GB, got %f", node.TotalMemoryGB)
	}
	if node.AvailableMemoryGB != 19.2 {
		t.Errorf("expected available memory 19.2, got %f", node.AvailableMemoryGB)
	}
	if node.ActiveTasks != 3 {
		t.Errorf("expected active tasks 3, got %d", node.ActiveTasks)
	}
}

func TestMasterClient_GetNode_Non200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "node not found")
	}))
	defer srv.Close()

	mc := NewMasterClient(config.ClusterMasterConfig{Address: srv.URL})
	_, err := mc.GetNode(context.Background(), "nonexistent")
	if err == nil {
		t.Fatal("expected error on non-200")
	}
	if !strings.Contains(err.Error(), "status 404") {
		t.Errorf("error should mention status 404: %v", err)
	}
}

func TestMasterClient_GetNode_DecodeError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "not json")
	}))
	defer srv.Close()

	mc := NewMasterClient(config.ClusterMasterConfig{Address: srv.URL})
	_, err := mc.GetNode(context.Background(), "worker-1")
	if err == nil {
		t.Fatal("expected decode error")
	}
}

func TestMasterClient_GetNode_ConnectionFailed(t *testing.T) {
	mc := NewMasterClient(config.ClusterMasterConfig{Address: "http://127.0.0.1:1"})
	mc.client.Timeout = 1e9
	_, err := mc.GetNode(context.Background(), "worker-1")
	if err == nil {
		t.Fatal("expected connection error")
	}
}

func TestMasterClient_SubmitTask_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/tasks/submit" {
			t.Errorf("expected /api/tasks/submit, got %s", r.URL.Path)
		}
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("expected Content-Type application/json")
		}
		if r.Header.Get("Authorization") != "Bearer task-token" {
			t.Errorf("missing auth header")
		}

		var req TaskSubmitRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}

		resp := TaskSubmitResponse{
			TaskID:    "task-123",
			Name:      req.Name,
			Status:    "assigned",
			NodeID:    "worker-1",
			CreatedAt: 1700000000.0,
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	mc := NewMasterClient(config.ClusterMasterConfig{
		Address:     srv.URL,
		SharedToken: "task-token",
	})

	req := &TaskSubmitRequest{
		Name:               "test-task",
		Mode:               "inference",
		ModelName:          "qwen-7b",
		TimeoutSeconds:     300,
		User:               "test-user",
		RequiredCapability: "gpu",
		PreferredNodeID:    "worker-1",
		Priority:           1,
	}
	resp, err := mc.SubmitTask(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.TaskID != "task-123" {
		t.Errorf("expected task-123, got %s", resp.TaskID)
	}
	if resp.NodeID != "worker-1" {
		t.Errorf("expected worker-1, got %s", resp.NodeID)
	}
	if resp.Status != "assigned" {
		t.Errorf("expected assigned, got %s", resp.Status)
	}
}

func TestMasterClient_SubmitTask_Non200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "no available nodes")
	}))
	defer srv.Close()

	mc := NewMasterClient(config.ClusterMasterConfig{Address: srv.URL})
	req := &TaskSubmitRequest{Name: "test", Mode: "inference", ModelName: "test"}
	_, err := mc.SubmitTask(context.Background(), req)
	if err == nil {
		t.Fatal("expected error on non-200")
	}
	if !strings.Contains(err.Error(), "status 503") {
		t.Errorf("error should mention status 503: %v", err)
	}
}

func TestMasterClient_SubmitTask_DecodeError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "not json")
	}))
	defer srv.Close()

	mc := NewMasterClient(config.ClusterMasterConfig{Address: srv.URL})
	req := &TaskSubmitRequest{Name: "test", Mode: "inference", ModelName: "test"}
	_, err := mc.SubmitTask(context.Background(), req)
	if err == nil {
		t.Fatal("expected decode error")
	}
}

func TestMasterClient_SubmitTask_ConnectionFailed(t *testing.T) {
	mc := NewMasterClient(config.ClusterMasterConfig{Address: "http://127.0.0.1:1"})
	mc.client.Timeout = 1e9
	req := &TaskSubmitRequest{Name: "test", Mode: "inference", ModelName: "test"}
	_, err := mc.SubmitTask(context.Background(), req)
	if err == nil {
		t.Fatal("expected connection error")
	}
}

func TestMasterClient_SubmitTask_NoSharedToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("Authorization should not be set when no shared token")
		}
		w.WriteHeader(http.StatusOK)
		resp := TaskSubmitResponse{TaskID: "task-1", Status: "assigned", NodeID: "w1", CreatedAt: 1.0}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	mc := NewMasterClient(config.ClusterMasterConfig{Address: srv.URL})
	req := &TaskSubmitRequest{Name: "test", Mode: "inference", ModelName: "test"}
	_, err := mc.SubmitTask(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
}

func TestMasterClient_RoutingSummary_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/routing/summary" {
			t.Errorf("expected /api/routing/summary, got %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer routing-token" {
			t.Errorf("missing auth header")
		}
		resp := MasterRoutingSummary{
			Strategy:    "balanced",
			NodeCount:   5,
			AvgScore:    0.45,
			AvgQueueLen: 12,
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	mc := NewMasterClient(config.ClusterMasterConfig{
		Address:     srv.URL,
		SharedToken: "routing-token",
	})

	summary, err := mc.RoutingSummary(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if summary.Strategy != "balanced" {
		t.Errorf("expected balanced, got %s", summary.Strategy)
	}
	if summary.NodeCount != 5 {
		t.Errorf("expected 5 nodes, got %d", summary.NodeCount)
	}
	if summary.AvgScore != 0.45 {
		t.Errorf("expected 0.45, got %f", summary.AvgScore)
	}
	if summary.AvgQueueLen != 12 {
		t.Errorf("expected 12 queued tasks, got %f", summary.AvgQueueLen)
	}
}

func TestMasterClient_RoutingSummary_Non200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "error")
	}))
	defer srv.Close()

	mc := NewMasterClient(config.ClusterMasterConfig{Address: srv.URL})
	_, err := mc.RoutingSummary(context.Background())
	if err == nil {
		t.Fatal("expected error on non-200")
	}
}

func TestMasterClient_RoutingSummary_DecodeError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "not json")
	}))
	defer srv.Close()

	mc := NewMasterClient(config.ClusterMasterConfig{Address: srv.URL})
	_, err := mc.RoutingSummary(context.Background())
	if err == nil {
		t.Fatal("expected decode error")
	}
}

func TestMasterClient_RoutingSummary_ConnectionFailed(t *testing.T) {
	mc := NewMasterClient(config.ClusterMasterConfig{Address: "http://127.0.0.1:1"})
	mc.client.Timeout = 1e9
	_, err := mc.RoutingSummary(context.Background())
	if err == nil {
		t.Fatal("expected connection error")
	}
}

func TestMasterClient_HealthCheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(MasterNodesResponse{Total: 0, Online: 0})
	}))
	defer srv.Close()

	mc := NewMasterClient(config.ClusterMasterConfig{Address: srv.URL})
	if err := mc.HealthCheck(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestMasterClient_HealthCheck_Failure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	mc := NewMasterClient(config.ClusterMasterConfig{Address: srv.URL})
	if err := mc.HealthCheck(context.Background()); err == nil {
		t.Fatal("expected error on 500")
	}
}

func TestMasterClient_doRequest_BadURL(t *testing.T) {
	mc := NewMasterClient(config.ClusterMasterConfig{
		Address:     "://bad-address",
		SharedToken: "token",
	})
	_, err := mc.doRequest(context.Background(), http.MethodGet, "/test")
	if err == nil {
		t.Fatal("expected error on bad URL")
	}
}

func TestMasterClient_doRequest_NoSharedToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("Authorization should not be set when no shared token")
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(MasterNodesResponse{})
	}))
	defer srv.Close()

	mc := NewMasterClient(config.ClusterMasterConfig{Address: srv.URL})
	_, err := mc.doRequest(context.Background(), http.MethodGet, "/api/nodes")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDiscovery_MasterMode_Sync(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := MasterNodesResponse{
			Total:  1,
			Online: 1,
			Nodes: []MasterNodeInfo{
				{NodeID: "worker-1", IPAddress: "10.0.0.1", Port: 8100, DeviceModel: "M2", TotalMemoryGB: 32, AvailableMemoryGB: 22.4, Status: "online", ActiveTasks: 2},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	cfg := config.ClusterConfig{
		Enabled:      true,
		Mode:         config.ClusterModeMaster,
		Master:       config.ClusterMasterConfig{Address: srv.URL},
		LoadBalancer: "least-connections",
	}

	d := NewDiscovery(cfg)
	d.syncFromMaster()

	all := d.AllNodes()
	if len(all) != 1 {
		t.Fatalf("expected 1 node after sync, got %d", len(all))
	}

	n, ok := d.GetNode("worker-1")
	if !ok {
		t.Fatal("worker-1 not found")
	}
	if n.Address != "http://10.0.0.1:8100" {
		t.Errorf("expected address http://10.0.0.1:8100, got %s", n.Address)
	}
	if n.State() != NodeStateHealthy {
		t.Errorf("expected healthy for online node, got %s", n.State())
	}
	metrics := n.RemoteMetrics()
	if math.Abs(metrics.MemoryUsedRatio-0.3) > 1e-9 {
		t.Errorf("expected mem_used 0.3, got %.12f", metrics.MemoryUsedRatio)
	}
	if metrics.QueueDepth != 2 {
		t.Errorf("expected queue_depth 2, got %d", metrics.QueueDepth)
	}
	if d.HealthyNodes() != 1 {
		t.Errorf("expected 1 healthy, got %d", d.HealthyNodes())
	}
}

func TestDiscovery_MasterMode_SelectNode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := MasterNodesResponse{
			Total:  2,
			Online: 2,
			Nodes: []MasterNodeInfo{
				{NodeID: "worker-1", IPAddress: "10.0.0.1", Port: 8100, DeviceModel: "M2", TotalMemoryGB: 32, AvailableMemoryGB: 32, Status: "online"},
				{NodeID: "worker-2", IPAddress: "10.0.0.2", Port: 8100, DeviceModel: "M2Ultra", TotalMemoryGB: 128, AvailableMemoryGB: 128, Status: "online"},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	cfg := config.ClusterConfig{
		Enabled:      true,
		Mode:         config.ClusterModeMaster,
		Master:       config.ClusterMasterConfig{Address: srv.URL},
		LoadBalancer: "least-connections",
	}

	d := NewDiscovery(cfg)
	d.syncFromMaster()

	selected, err := d.SelectNode("least-connections")
	if err != nil {
		t.Fatal(err)
	}
	if selected.ID != "worker-1" && selected.ID != "worker-2" {
		t.Errorf("unexpected node selected: %s", selected.ID)
	}
}

func TestDiscovery_MasterMode_SyncUpdateExistingNode(t *testing.T) {
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		if callCount == 1 {
			resp := MasterNodesResponse{
				Total: 1, Online: 1,
				Nodes: []MasterNodeInfo{
					{NodeID: "w1", IPAddress: "10.0.0.1", Port: 8100, DeviceModel: "M2", TotalMemoryGB: 32, AvailableMemoryGB: 25.6, Status: "online", ActiveTasks: 1},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		} else {
			resp := MasterNodesResponse{
				Total: 1, Online: 1,
				Nodes: []MasterNodeInfo{
					{NodeID: "w1", IPAddress: "10.0.0.1", Port: 8100, DeviceModel: "M2Ultra", TotalMemoryGB: 64, AvailableMemoryGB: 32, Status: "online", ActiveTasks: 5},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		}
	}))
	defer srv.Close()

	cfg := config.ClusterConfig{
		Enabled:      true,
		Mode:         config.ClusterModeMaster,
		Master:       config.ClusterMasterConfig{Address: srv.URL},
		LoadBalancer: "least-connections",
	}

	d := NewDiscovery(cfg)
	d.syncFromMaster()

	n, _ := d.GetNode("w1")
	if n.GPU != "M2" {
		t.Errorf("expected M2 after first sync, got %s", n.GPU)
	}

	d.syncFromMaster()
	n, _ = d.GetNode("w1")
	if n.GPU != "M2Ultra" {
		t.Errorf("expected M2Ultra after second sync, got %s", n.GPU)
	}
	if n.MemoryGB != 64 {
		t.Errorf("expected 64 GB, got %d", n.MemoryGB)
	}
	metrics := n.RemoteMetrics()
	if metrics.MemoryUsedRatio != 0.5 {
		t.Errorf("expected mem_used 0.5, got %f", metrics.MemoryUsedRatio)
	}
	if metrics.QueueDepth != 5 {
		t.Errorf("expected queue_depth 5, got %d", metrics.QueueDepth)
	}
}

func TestDiscovery_MasterMode_SyncRemoveNode(t *testing.T) {
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		if callCount == 1 {
			resp := MasterNodesResponse{
				Total: 2, Online: 2,
				Nodes: []MasterNodeInfo{
					{NodeID: "w1", IPAddress: "10.0.0.1", Port: 8100, DeviceModel: "M2", TotalMemoryGB: 32, AvailableMemoryGB: 32, Status: "online"},
					{NodeID: "w2", IPAddress: "10.0.0.2", Port: 8100, DeviceModel: "M2", TotalMemoryGB: 32, AvailableMemoryGB: 32, Status: "online"},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		} else {
			resp := MasterNodesResponse{
				Total: 1, Online: 1,
				Nodes: []MasterNodeInfo{
					{NodeID: "w1", IPAddress: "10.0.0.1", Port: 8100, DeviceModel: "M2", TotalMemoryGB: 32, AvailableMemoryGB: 32, Status: "online"},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		}
	}))
	defer srv.Close()

	cfg := config.ClusterConfig{
		Enabled:      true,
		Mode:         config.ClusterModeMaster,
		Master:       config.ClusterMasterConfig{Address: srv.URL},
		LoadBalancer: "least-connections",
	}

	d := NewDiscovery(cfg)
	d.syncFromMaster()
	if len(d.AllNodes()) != 2 {
		t.Fatalf("expected 2 nodes, got %d", len(d.AllNodes()))
	}

	d.syncFromMaster()
	if len(d.AllNodes()) != 1 {
		t.Fatalf("expected 1 node after removal, got %d", len(d.AllNodes()))
	}
	_, ok := d.GetNode("w2")
	if ok {
		t.Error("w2 should be removed")
	}
}

func TestDiscovery_MasterMode_SyncOfflineNode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := MasterNodesResponse{
			Total: 1, Online: 0,
			Nodes: []MasterNodeInfo{
				{NodeID: "w1", IPAddress: "10.0.0.1", Port: 8100, DeviceModel: "M2", TotalMemoryGB: 32, AvailableMemoryGB: 32, Status: "offline"},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	cfg := config.ClusterConfig{
		Enabled:      true,
		Mode:         config.ClusterModeMaster,
		Master:       config.ClusterMasterConfig{Address: srv.URL},
		LoadBalancer: "least-connections",
	}

	d := NewDiscovery(cfg)
	d.syncFromMaster()

	n, _ := d.GetNode("w1")
	if n.State() != NodeStateUnhealthy {
		t.Errorf("expected unhealthy for offline node, got %s", n.State())
	}
}

func TestDiscovery_MasterMode_SyncNoClient(t *testing.T) {
	cfg := config.ClusterConfig{
		Enabled:      true,
		Mode:         config.ClusterModeMaster,
		LoadBalancer: "least-connections",
	}
	d := NewDiscovery(cfg)
	d.syncFromMaster()
	if len(d.AllNodes()) != 0 {
		t.Errorf("expected 0 nodes when no master client")
	}
}

func TestDiscovery_MasterMode_SyncFailedRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	cfg := config.ClusterConfig{
		Enabled:      true,
		Mode:         config.ClusterModeMaster,
		Master:       config.ClusterMasterConfig{Address: srv.URL},
		LoadBalancer: "least-connections",
	}

	d := NewDiscovery(cfg)
	d.syncFromMaster()
	if len(d.AllNodes()) != 0 {
		t.Errorf("expected 0 nodes on failed sync, got %d", len(d.AllNodes()))
	}
}
