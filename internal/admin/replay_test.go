package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fusion-gateway/fusion-gateway/internal/insights"
	"github.com/fusion-gateway/fusion-gateway/internal/middleware"
)

type replayRecordingExecutor struct {
	mu              sync.Mutex
	calls           int
	request         *http.Request
	body            []byte
	response        *http.Response
	err             error
	entered         chan struct{}
	release         chan struct{}
	respondOnCancel bool
}

func (f *replayRecordingExecutor) Do(request *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(request.Body)
	f.mu.Lock()
	f.calls++
	f.request = request
	f.body = body
	f.mu.Unlock()
	if f.entered != nil {
		close(f.entered)
		select {
		case <-f.release:
		case <-request.Context().Done():
			if f.respondOnCancel {
				return f.response, nil
			}
			return nil, request.Context().Err()
		}
	}
	return f.response, f.err
}

func (f *replayRecordingExecutor) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func replayExecutorResponse(request *http.Request, status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{
		"X-Request-ID": []string{request.Header.Get("X-Request-ID")},
	}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestReplayConfirmationAndStoredEndpointValidation(t *testing.T) {
	for _, test := range []struct {
		name     string
		request  ReplayRequest
		endpoint string
		want     int
	}{
		{"confirmation required", ReplayRequest{}, "/v1/chat/completions", http.StatusBadRequest},
		{"false is not confirmation", ReplayRequest{ConfirmLive: false}, "/v1/chat/completions", http.StatusBadRequest},
		{"one millisecond timeout rejected", ReplayRequest{ConfirmLive: true, ClientTimeoutMS: 1}, "/v1/chat/completions", http.StatusBadRequest},
		{"unsupported stored endpoint", ReplayRequest{ConfirmLive: true}, "/v1/images/generations", http.StatusUnprocessableEntity},
	} {
		t.Run(test.name, func(t *testing.T) {
			executor := &replayRecordingExecutor{}
			status, response, err := executeReplayHandler(context.Background(), executor,
				insights.RequestEvidence{OriginalRequestID: "original-req", Endpoint: test.endpoint},
				[]byte(`{"model":"m","messages":[]}`), test.request)
			if status != test.want || err != nil || response != nil {
				t.Fatalf("status=%d response=%#v err=%v, want %d, nil, nil", status, response, err, test.want)
			}
			if executor.count() != 0 {
				t.Fatal("validation must happen before dispatch")
			}
		})
	}
}

func TestReplayNormalizeForEndpoint(t *testing.T) {
	normalized, transformations, err := replayNormalizeForEndpoint(
		[]byte(`{"model":"m","prompt":"hi","stream":true,"api_key":"secret","authorization":"secret","password":"secret"}`),
		"/v1/completions")
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(normalized, &body); err != nil {
		t.Fatal(err)
	}
	if body["stream"] != false || body["prompt"] != "hi" {
		t.Fatalf("stored completions body changed incorrectly: %#v", body)
	}
	for _, key := range []string{"api_key", "authorization", "password"} {
		if _, present := body[key]; present {
			t.Fatalf("credential field %s survived", key)
		}
	}
	if len(transformations) != 2 || transformations[0] != "stream_forced_false" || transformations[1] != "credentials_stripped" {
		t.Fatalf("transformations = %#v", transformations)
	}
	for _, endpoint := range []string{"", "/v1/audio/speech", "/v1/images/generations", "https://example.com/v1/chat/completions"} {
		if _, _, err := replayNormalizeForEndpoint([]byte(`{"model":"m"}`), endpoint); err == nil {
			t.Fatalf("endpoint %q must be rejected", endpoint)
		}
	}
}

func TestReplayExecuteCorrelationAndDeadline(t *testing.T) {
	executor := &replayRecordingExecutor{response: &http.Response{StatusCode: 200,
		Header: http.Header{"X-Request-Id": []string{"replay-new-id"}},
		Body:   io.NopCloser(strings.NewReader(`{"ok":true}`))}}
	now := time.Date(2026, 12, 22, 1, 2, 3, 0, time.UTC)
	result, err := executeReplay(context.Background(), executor,
		insights.RequestEvidence{OriginalRequestID: "original-req", Endpoint: "/v1/chat/completions"},
		[]byte(`{"model":"m","messages":[],"stream":true,"api_key":"secret"}`),
		ReplayRequest{ConfirmLive: true, ClientTimeoutMS: 999999}, "replay-new-id", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != "completed" || result.Status != 200 || result.NewRequestID != "replay-new-id" ||
		result.OriginalRequestID != "original-req" || result.ReplayID != "replay-new-id" || result.EffectiveTimeoutMS != 300000 {
		t.Fatalf("unexpected result: %#v", result)
	}
	request := executor.request
	if request.URL.Path != "/v1/chat/completions" || request.Header.Get("X-Request-ID") != "replay-new-id" ||
		request.Header.Get("X-Fusion-Replay-Original-Request-ID") != "original-req" ||
		request.Header.Get("Authorization") != "Bearer replay-master-key" {
		t.Fatalf("outbound correlation mismatch: %s %#v", request.URL, request.Header)
	}
	entry := middleware.InitRequestLog(request.Clone(request.Context()))
	if entry.ReplayOriginalRequestID != "original-req" || entry.ReplayID != "replay-new-id" {
		t.Fatalf("outbound replay must carry trusted server proof: %#v", entry)
	}
	deadline, ok := request.Context().Deadline()
	if !ok || deadline.Sub(now) != 300*time.Second {
		t.Fatalf("deadline = %v, %v", deadline, ok)
	}
	var body map[string]any
	if err := json.Unmarshal(executor.body, &body); err != nil {
		t.Fatal(err)
	}
	if body["stream"] != false || body["api_key"] != nil {
		t.Fatalf("unsafe normalized body: %#v", body)
	}
	if len(result.Transformations) != 2 || !result.StartedAt.Equal(now) || !result.FinishedAt.Equal(now) {
		t.Fatalf("incomplete evidence: %#v", result)
	}
}

func TestReplayExecuteOutcomes(t *testing.T) {
	for _, test := range []struct {
		name       string
		status     int
		body       string
		wrongID    bool
		want       string
		wantStatus int
	}{
		{"upstream failure", 502, `{"error":"bad gateway"}`, false, "upstream_error", 502},
		{"malformed success", 200, `{broken`, false, "invalid_upstream_response", 200},
		{"missing correlation", 200, `{"ok":true}`, true, "correlation_failed", 200},
	} {
		t.Run(test.name, func(t *testing.T) {
			executor := &replayRecordingExecutor{response: &http.Response{StatusCode: 200,
				Header: http.Header{"X-Request-Id": []string{"replay-new-id"}},
				Body:   io.NopCloser(strings.NewReader(`{"ok":true}`))}}
			executor.response.StatusCode = test.status
			executor.response.Body = io.NopCloser(strings.NewReader(test.body))
			if test.wrongID {
				executor.response.Header.Set("X-Request-ID", "different-id")
			}
			result, err := executeReplay(context.Background(), executor,
				insights.RequestEvidence{OriginalRequestID: "original-req", Endpoint: "/v1/chat/completions"},
				[]byte(`{"model":"m"}`), ReplayRequest{ConfirmLive: true}, "replay-new-id", time.Now)
			if err != nil || result.Outcome != test.want || result.Status != test.wantStatus || len(result.Response) != 0 {
				t.Fatalf("result=%#v err=%v", result, err)
			}
		})
	}
}

func TestReplayExecuteResponseCap(t *testing.T) {
	exact := []byte(`{"data":"` + strings.Repeat("a", replayMaxBody-len(`{"data":""}`)) + `"}`)
	if len(exact) != replayMaxBody {
		t.Fatalf("fixture length = %d", len(exact))
	}
	for _, test := range []struct {
		name string
		body []byte
		want string
	}{{"exact cap accepted", exact, "completed"}, {"oversized rejected", append(exact[:len(exact)-1], ' ', '}'), "response_too_large"}} {
		t.Run(test.name, func(t *testing.T) {
			executor := &replayRecordingExecutor{response: &http.Response{StatusCode: 200,
				Header: http.Header{"X-Request-Id": []string{"replay-new-id"}},
				Body:   io.NopCloser(bytes.NewReader(test.body))}}
			result, err := executeReplay(context.Background(), executor,
				insights.RequestEvidence{OriginalRequestID: "original-req", Endpoint: "/v1/chat/completions"},
				[]byte(`{"model":"m"}`), ReplayRequest{ConfirmLive: true}, "replay-new-id", time.Now)
			if err != nil || result.Outcome != test.want {
				t.Fatalf("result=%#v err=%v", result, err)
			}
			if test.want == "response_too_large" && len(result.Response) != 0 {
				t.Fatal("oversized response body must not be returned")
			}
		})
	}
}

func TestReplayExecuteClientDisconnected(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	executor := &replayRecordingExecutor{}
	result, err := executeReplay(ctx, executor,
		insights.RequestEvidence{OriginalRequestID: "original-req", Endpoint: "/v1/chat/completions"},
		[]byte(`{"model":"m"}`), ReplayRequest{ConfirmLive: true}, "replay-new-id", time.Now)
	if err != nil || result.Outcome != "client_disconnected" || executor.count() != 0 {
		t.Fatalf("pre-cancel result=%#v err=%v calls=%d", result, err, executor.count())
	}

	ctx, cancel = context.WithCancel(context.Background())
	executor = &replayRecordingExecutor{entered: make(chan struct{}), respondOnCancel: true,
		response: &http.Response{StatusCode: 200, Header: http.Header{"X-Request-Id": []string{"replay-new-id"}},
			Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}}
	type execution struct {
		result *ReplayResponse
		err    error
	}
	done := make(chan execution, 1)
	go func() {
		result, err := executeReplay(ctx, executor,
			insights.RequestEvidence{OriginalRequestID: "original-req", Endpoint: "/v1/chat/completions"},
			[]byte(`{"model":"m"}`), ReplayRequest{ConfirmLive: true}, "replay-new-id", time.Now)
		done <- execution{result, err}
	}()
	<-executor.entered
	cancel()
	completed := <-done
	if completed.err != nil || completed.result.Outcome != "client_disconnected" ||
		completed.result.Status != 200 || completed.result.NewRequestID != "replay-new-id" || len(completed.result.Response) != 0 {
		t.Fatalf("in-flight result=%#v err=%v", completed.result, completed.err)
	}

	ctx, cancel = context.WithCancel(context.Background())
	executor = &replayRecordingExecutor{entered: make(chan struct{})}
	done = make(chan execution, 1)
	go func() {
		result, err := executeReplay(ctx, executor,
			insights.RequestEvidence{OriginalRequestID: "original-req", Endpoint: "/v1/chat/completions"},
			[]byte(`{"model":"m"}`), ReplayRequest{ConfirmLive: true}, "replay-new-id", time.Now)
		done <- execution{result, err}
	}()
	<-executor.entered
	cancel()
	completed = <-done
	if completed.err != nil || completed.result.Outcome != "client_disconnected" ||
		completed.result.Status != 0 || completed.result.NewRequestID != "replay-new-id" {
		t.Fatalf("cancelled transport result=%#v err=%v", completed.result, completed.err)
	}
}

func TestReplayExecuteExecutorError(t *testing.T) {
	executor := &replayRecordingExecutor{err: errors.New("transport failed")}
	result, err := executeReplay(context.Background(), executor,
		insights.RequestEvidence{OriginalRequestID: "original-req", Endpoint: "/v1/chat/completions"},
		[]byte(`{"model":"m"}`), ReplayRequest{ConfirmLive: true}, "replay-new-id", time.Now)
	if result != nil || err == nil {
		t.Fatalf("transport errors need normal upstream mapping: result=%#v err=%v", result, err)
	}
}
