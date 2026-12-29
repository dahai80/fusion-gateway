//go:build unix

package shm

import (
    "encoding/binary"
    "io"
    "net"
    "errors"
    "fmt"
    "os"
    "sync/atomic"
    "testing"
)

// #953: Go anchor must produce a byte layout the Rust crate attaches to.
// These assertions mirror fusion-shm/core/src/layout.rs.

func Test953_ArenaCreateAndLayout(t *testing.T) {
    video := RingGeometry{NumSlots: 4, SlotBytes: 8 * 1024 * 1024}
    audio := RingGeometry{NumSlots: 8, SlotBytes: 64 * 1024}
    a, err := Create(1, 3000, video, audio)
    if err != nil {
        t.Fatalf("create: %v", err)
    }
    defer a.Close()

    if video.SlotStride() != 8*1024*1024 {
        t.Fatalf("video stride: %d", video.SlotStride())
    }
    if audio.SlotStride() != 64*1024 {
        t.Fatalf("audio stride: %d", audio.SlotStride())
    }
    for _, g := range []RingGeometry{video, audio} {
        if g.SlotOffset(0)%PageSize != 0 {
            t.Fatalf("slot offset not 16KB aligned: %d", g.SlotOffset(0))
        }
    }

    // Ring 0 header sanity at offset 0.
    hdr := a.RingSlice(0)[:headerSize]
    if string(hdr[0:8]) != Magic {
        t.Fatalf("magic: %q", hdr[0:8])
    }
    if got := binary.LittleEndian.Uint32(hdr[8:12]); got != LayoutVersion {
        t.Fatalf("version: %d", got)
    }
    if got := binary.LittleEndian.Uint64(hdr[24:32]); got != uint64(video.SlotOffset(0)) {
        t.Fatalf("arena_offset: %d want %d", got, video.SlotOffset(0))
    }

    // Ring 1 header starts exactly at ring 0's total size.
    hdr1 := a.RingSlice(1)[:headerSize]
    if string(hdr1[0:8]) != Magic {
        t.Fatalf("ring1 magic: %q", hdr1[0:8])
    }
}

func Test953_ClearReaderBit(t *testing.T) {
    g := RingGeometry{NumSlots: 2, SlotBytes: 64 * 1024}
    a, err := Create(2, 3000, g)
    if err != nil {
        t.Fatalf("create: %v", err)
    }
    defer a.Close()

    off := g.descriptorOffset(0)
    cell := ptrAt(a, 0, off)
    // Simulate worker 3 + worker 5 holding reader bits (READY state).
    *cell = (uint64(7) << 34) | (SlotReady << 32) | (1<<3 | 1<<5)
    a.ClearReaderBit(3)
    after := *ptrAt(a, 0, off)
    if after&(1<<3) != 0 {
        t.Fatalf("worker 3 bit not cleared: %x", after)
    }
    if after&(1<<5) == 0 {
        t.Fatalf("worker 5 bit clobbered: %x", after)
    }
}

func Test953_DistributorHandoffRoundtrip(t *testing.T) {
    const name = "a"
    g := RingGeometry{NumSlots: 4, SlotBytes: 64 * 1024}
    a, err := Create(3, 3000, g)
    if err != nil {
        t.Fatalf("create: %v", err)
    }
    defer a.Close()

    sock := fmt.Sprintf("/tmp/fshm-test-%d-%s.sock", os.Getpid(), name)
    d, err := StartDistributor(sock, a)
    if err != nil {
        t.Fatalf("start: %v", err)
    }
    defer d.Stop()

    conn, err := net.Dial("unix", sock)
    if err != nil {
        t.Fatalf("dial: %v", err)
    }
    defer conn.Close()
    uconn := conn.(*net.UnixConn)

    var h hello
    h.Magic = binary.LittleEndian.Uint32(helloMagic[:])
    h.Ring = 0
    h.WorkerID = 2
    if err := binary.Write(conn, binary.LittleEndian, h); err != nil {
        t.Fatalf("send hello: %v", err)
    }

    // Receive payload + fd.
    buf := make([]byte, 64)
    oob := make([]byte, 128)
    n, oobn, _, _, err := uconn.ReadMsgUnix(buf, oob)
    if err != nil {
        t.Fatalf("recvmsg: %v", err)
    }
    if n != 64 {
        t.Fatalf("payload len: %d", n)
    }
    if oobn == 0 {
        t.Fatalf("no ancillary data (fd missing)")
    }
    fds, err := parseUnixRights(oob[:oobn])
    if err != nil || len(fds) != 1 {
        t.Fatalf("parse rights: fds=%v err=%v", fds, err)
    }
    defer closeFD(fds[0])

    if string(buf[20:28]) != Magic {
        t.Fatalf("payload magic: %q", buf[20:28])
    }
    if got := binary.LittleEndian.Uint32(buf[0:4]); got != uint32(g.NumSlots) {
        t.Fatalf("payload num_slots: %d", got)
    }

    // Plant worker 2's bit BEFORE disconnecting: the EOF reclamation runs
    // once and clears whatever bits are present at that moment, so the bit
    // must already be planted when conn.Close() triggers it (planting after
    // the reclaim raced past is the flake this ordering fixes).
    cell := ptrAt(a, 0, g.descriptorOffset(0))
    atomic.StoreUint64(cell, SlotReady<<32 | 1<<2)
    _ = conn.Close()
    deadline := 50
    for i := 0; i < deadline; i++ {
        if *cell&(1<<2) == 0 {
            return // reclaimed
        }
        sleepMS(20)
    }
    t.Fatalf("worker 2 bits not reclaimed after disconnect")
}

func Test953_DistributorRejectsBadHello(t *testing.T) {
    const name = "b"
    g := RingGeometry{NumSlots: 2, SlotBytes: 64 * 1024}
    a, err := Create(4, 3000, g)
    if err != nil {
        t.Fatalf("create: %v", err)
    }
    defer a.Close()
    sock := fmt.Sprintf("/tmp/fshm-test-%d-%s.sock", os.Getpid(), name)
    d, err := StartDistributor(sock, a)
    if err != nil {
        t.Fatalf("start: %v", err)
    }
    defer d.Stop()

    conn, err := net.Dial("unix", sock)
    if err != nil {
        t.Fatalf("dial: %v", err)
    }
    defer conn.Close()
    uconn := conn.(*net.UnixConn)
    // Bad magic: server closes without sending any fd.
    if err := binary.Write(conn, binary.LittleEndian, hello{Magic: 0xdeadbeef}); err != nil {
        t.Fatalf("write: %v", err)
    }
    oob := make([]byte, 128)
    _, oobn, _, _, err := uconn.ReadMsgUnix(make([]byte, 64), oob)
    if err == nil && oobn > 0 {
        t.Fatalf("bad hello should not receive an fd")
    }
    if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
        t.Fatalf("unexpected error: %v", err)
    }
}
