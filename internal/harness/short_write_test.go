package harness

import (
    "context"
    "errors"
    "io"
    "os"
    "path/filepath"
    "testing"
)

func TestWALShortWriteQuarantinesPartialSuffix(t *testing.T) {
    dir := t.TempDir()
    spool, err := NewSpool(SpoolConfig{Dir: dir, SocketPath: filepath.Join(dir, "dead.sock"), MaxQueue: 1, MaxRecords: 2, MaxBytes: 1 << 20, BatchSize: 1})
    if err != nil {
        t.Fatal(err)
    }
    defer spool.Close()
    valid, err := marshalWALRecord(walRecord{Event: testEvent("complete")})
    if err != nil {
        t.Fatal(err)
    }
    if err := os.WriteFile(filepath.Join(dir, walFileName), valid, 0o600); err != nil {
        t.Fatal(err)
    }
    spool.walSize = int64(len(valid))
    spool.records = []pendingRecord{{offset: 0, end: int64(len(valid)), event: testEvent("complete")}}
    restore := writeWALBytes
    writeWALBytes = func(file *os.File, data []byte) (int, error) {
        return file.Write(data[:len(data)/2])
    }
    defer func() { writeWALBytes = restore }()
    if err := spool.appendEvents([]PostLLMEvent{testEvent("partial")}); !errors.Is(err, io.ErrShortWrite) {
        t.Fatalf("short WAL write was not surfaced: %v", err)
    }
    info, err := os.Stat(filepath.Join(dir, walFileName))
    if err != nil {
        t.Fatal(err)
    }
    if info.Size() != int64(len(valid)) {
        t.Fatalf("partial suffix remains in live WAL: %d", info.Size())
    }
    matches, err := filepath.Glob(filepath.Join(dir, "*.corrupt-*"))
    if err != nil || len(matches) != 1 {
        t.Fatalf("short-write suffix was not quarantined: %v %#v", err, matches)
    }
    if spool.walSize != int64(len(valid)) {
        t.Fatalf("in-memory WAL size diverged: %d", spool.walSize)
    }
    if err := spool.Flush(context.Background()); err == nil {
        t.Fatal("dead peer should retain recovered complete event")
    }
}
