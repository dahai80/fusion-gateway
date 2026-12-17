package harness

import (
    "context"
    "encoding/json"
    "os"
    "path/filepath"
    "testing"
)

func TestSpoolRecoveryRejectsInvalidManifestAndRecordBounds(t *testing.T) {
    tests := []struct {
        name       string
        records    int
        maxRecords int
        ackOffset  int64
    }{
        {name: "record_bound", records: 2, maxRecords: 1},
        {name: "ack_beyond_wal", records: 1, maxRecords: 4, ackOffset: 1 << 20},
        {name: "ack_inside_record", records: 2, maxRecords: 4, ackOffset: 1},
    }
    for _, test := range tests {
        t.Run(test.name, func(t *testing.T) {
            dir := t.TempDir()
            var data []byte
            for i := 0; i < test.records; i++ {
                record, err := marshalWALRecord(walRecord{Event: testEvent("bound")})
                if err != nil {
                    t.Fatal(err)
                }
                data = append(data, record...)
            }
            if err := os.WriteFile(filepath.Join(dir, walFileName), data, 0o600); err != nil {
                t.Fatal(err)
            }
            manifest, err := json.Marshal(walManifest{AckOffset: test.ackOffset})
            if err != nil {
                t.Fatal(err)
            }
            if err := os.WriteFile(filepath.Join(dir, walManifestName), manifest, 0o600); err != nil {
                t.Fatal(err)
            }
            _, err = NewSpool(SpoolConfig{Dir: dir, SocketPath: shortSocketPath(t), MaxRecords: test.maxRecords, MaxBytes: 1 << 20})
            if err == nil {
                t.Fatal("invalid recovered WAL state must fail visibly")
            }
        })
    }
}

func TestSpoolRecoveryRespectsConfiguredByteBound(t *testing.T) {
    dir := t.TempDir()
    record, err := marshalWALRecord(walRecord{Event: testEvent("oversize")})
    if err != nil {
        t.Fatal(err)
    }
    if err := os.WriteFile(filepath.Join(dir, walFileName), record, 0o600); err != nil {
        t.Fatal(err)
    }
    _, err = NewSpool(SpoolConfig{Dir: dir, SocketPath: shortSocketPath(t), MaxBytes: int64(len(record) - 1), MaxRecords: 1})
    if err == nil {
        t.Fatal("oversize recovered WAL must fail instead of retaining an unbounded spool")
    }
}

func TestSpoolCancelDuringRetryDoesNotDropEvents(t *testing.T) {
    dir := t.TempDir()
    spool, err := NewSpool(SpoolConfig{Dir: dir, SocketPath: shortSocketPath(t), MaxQueue: 1, MaxRecords: 1, MaxBytes: 1 << 20, MaxRetries: 1})
    if err != nil {
        t.Fatal(err)
    }
    ctx, cancel := context.WithCancel(context.Background())
    cancel()
    if err := spool.appendEvents([]PostLLMEvent{testEvent("cancelled")}); err != nil {
        t.Fatal(err)
    }
    if err := spool.Flush(ctx); err == nil {
        t.Fatal("canceled flush must report cancellation")
    }
    spool.Close()
    if got := spool.Pending(); got != 1 {
        t.Fatalf("canceled retry dropped durable event: %d", got)
    }
}
