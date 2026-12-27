//go:build !unix

package shm

import (
    "fmt"
)

// Non-unix stub for the SCM_RIGHTS distributor (#953): fails closed.

type Distributor struct{}

func StartDistributor(socketPath string, arena *Arena) (*Distributor, error) {
    return nil, fmt.Errorf("fusion-shm distributor requires a unix platform")
}

func (d *Distributor) Stop() {}
