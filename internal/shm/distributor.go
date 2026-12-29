//go:build unix

// UDS SCM_RIGHTS distributor (#953): workers connect over a Unix stream
// socket, announce {ring, worker_id}, and receive the arena fd plus a
// config payload as ancillary data. On EOF the worker's reader bits are
// reclaimed from every descriptor.
package shm

import (
    "encoding/binary"
    "fmt"
    "sync"
    "log/slog"
    "net"
    "os"

    "golang.org/x/sys/unix"

    "github.com/fusion-gateway/fusion-gateway/internal/safego"
)

// hello is the 16-byte request a worker sends on connect.
type hello struct {
    Magic    uint32 // 'F','S','H','R'
    Ring     uint32
    WorkerID uint32
    _        uint32
}

var helloMagic = [4]byte{'F', 'S', 'H', 'R'}

// Distributor owns the listener socket and the arena it hands out.
type Distributor struct {
    arena *Arena
    ln    net.Listener
    done  chan struct{}
    // wg tracks in-flight handle goroutines so Stop can join them before
    // the caller munmaps the arena (ClearReaderBit touches arena memory).
    wg sync.WaitGroup
}

// StartDistributor listens on socketPath and serves fd handouts for arena.
// The caller owns the lifecycle: call Stop on shutdown.
func StartDistributor(socketPath string, arena *Arena) (*Distributor, error) {
    if err := os.Remove(socketPath); err != nil && !os.IsNotExist(err) {
        slog.Warn("fusion-shm stale socket removal failed", "path", socketPath, "error", err)
    }
    ln, err := net.Listen("unix", socketPath)
    if err != nil {
        return nil, fmt.Errorf("fusion-shm listen %s: %w", socketPath, err)
    }
    if err := os.Chmod(socketPath, 0o660); err != nil {
        slog.Warn("fusion-shm socket chmod failed", "path", socketPath, "error", err)
    }
    d := &Distributor{arena: arena, ln: ln, done: make(chan struct{})}
    safego.Go("fusion_shm_distributor", d.serve)
    slog.Info("fusion-shm distributor listening", "path", socketPath)
    return d, nil
}

func (d *Distributor) serve() {
    for {
        conn, err := d.ln.Accept()
        if err != nil {
            select {
            case <-d.done:
                return
            default:
            }
            slog.Error("fusion-shm accept failed", "error", err)
            return
        }
        d.wg.Add(1)
        safego.Go("fusion_shm_handle", func() {
            defer d.wg.Done()
            d.handle(conn)
        })
    }
}

func (d *Distributor) handle(conn net.Conn) {
    // Read loop below owns reclamation on EOF; this close is the safety net.
    defer conn.Close()
    uconn, ok := conn.(*net.UnixConn)
    if !ok {
        slog.Warn("fusion-shm non-unix connection rejected")
        return
    }
    var h hello
    if err := binary.Read(conn, binary.LittleEndian, &h); err != nil {
        slog.Warn("fusion-shm bad hello", "error", err)
        return
    }
    if h.Magic != binary.LittleEndian.Uint32(helloMagic[:]) {
        slog.Warn("fusion-shm hello magic mismatch")
        return
    }
    if int(h.Ring) >= len(d.arena.geoms) || h.WorkerID >= MaxWorkers {
        slog.Warn("fusion-shm hello out of range", "ring", h.Ring, "worker", h.WorkerID)
        return
    }

    g := d.arena.geoms[h.Ring]
    payload := make([]byte, 64)
    binary.LittleEndian.PutUint32(payload[0:4], uint32(g.NumSlots))
    binary.LittleEndian.PutUint64(payload[4:12], uint64(g.SlotStride()))
    binary.LittleEndian.PutUint64(payload[12:20], uint64(g.SlotOffset(0)))
    copy(payload[20:], Magic)

    if err := sendArenaFD(uconn, d.arena.fd, payload); err != nil {
        slog.Error("fusion-shm fd send failed", "worker", h.WorkerID, "error", err)
        return
    }
    slog.Info("fusion-shm fd distributed", "worker", h.WorkerID, "ring", h.Ring)

    // Hold the connection open; on EOF reclaim the worker.
    buf := make([]byte, 64)
    for {
        n, err := conn.Read(buf)
        if err != nil || n == 0 {
            slog.Info("fusion-shm worker gone, reclaiming reader bits", "worker", h.WorkerID)
            d.arena.ClearReaderBit(h.WorkerID)
            return
        }
    }
}

// Stop closes the listener and the socket file, then joins in-flight
// handle goroutines so reclamation finishes before the arena goes away.
func (d *Distributor) Stop() {
    close(d.done)
    _ = d.ln.Close()
    d.wg.Wait()
}

// sendArenaFD sends one fd with a payload over a Unix conn (SCM_RIGHTS).
func sendArenaFD(conn *net.UnixConn, fd int, payload []byte) error {
    rights := unix.UnixRights(fd)
    if _, _, err := conn.WriteMsgUnix(payload, rights, nil); err != nil {
        return fmt.Errorf("sendmsg SCM_RIGHTS: %w", err)
    }
    return nil
}
