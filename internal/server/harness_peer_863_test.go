package server

import (
    "bufio"
    "encoding/json"
    "net"
    "os"
    "path/filepath"
    "sync"
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/harness"
)

type harnessPostPeer863 struct {
    net.Listener
    wg sync.WaitGroup
}

func shortServerSocket863(t *testing.T) string {
    t.Helper()
    dir, err := os.MkdirTemp("/tmp", "fg-863-server-post-")
    if err != nil {
        t.Fatal(err)
    }
    t.Cleanup(func() { _ = os.RemoveAll(dir) })
    return filepath.Join(dir, "h.sock")
}

func startHarnessPostPeer863(t *testing.T, path string, events chan<- harness.PostLLMEvent) *harnessPostPeer863 {
    t.Helper()
    listener, err := net.Listen("unix", path)
    if err != nil {
        t.Fatal(err)
    }
    peer := &harnessPostPeer863{Listener: listener}
    peer.wg.Add(1)
    go func() {
        defer peer.wg.Done()
        for {
            conn, acceptErr := listener.Accept()
            if acceptErr != nil {
                return
            }
            peer.wg.Add(1)
            go func() {
                defer peer.wg.Done()
                defer conn.Close()
                scanner := bufio.NewScanner(conn)
                for scanner.Scan() {
                    var notification struct {
                        JSONRPC string `json:"jsonrpc"`
                        Method string `json:"method"`
                        Params harness.PostLLMEvent `json:"params"`
                    }
                    if json.Unmarshal(scanner.Bytes(), &notification) == nil && notification.JSONRPC == "2.0" && notification.Method == "post_llm" {
                        events <- notification.Params
                    }
                }
            }()
        }
    }()
    t.Cleanup(func() {
        _ = listener.Close()
        peer.wg.Wait()
    })
    return peer
}
