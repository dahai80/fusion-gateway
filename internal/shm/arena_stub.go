//go:build !unix

package shm

import (
    "fmt"
)

// Non-unix stub (#953): the fusion-shm anchor needs anonymous shared
// memory + SCM_RIGHTS, which windows does not provide. The package still
// compiles so the gateway binary builds on windows; enabling shm there
// fails closed at startup.

type Arena struct{}

func Create(seq uint64, leaseTTLMS uint64, geoms ...RingGeometry) (*Arena, error) {
    return nil, fmt.Errorf("fusion-shm anchor requires a unix platform")
}

func (a *Arena) Fd() int                        { return -1 }
func (a *Arena) RingSlice(i int) []byte         { return nil }
func (a *Arena) ClearReaderBit(workerID uint32) {}
func (a *Arena) Close() error                   { return nil }
