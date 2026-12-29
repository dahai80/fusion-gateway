package insights

import (
	"sync"
	"time"
)

type PersistenceSnapshot struct {
	Enqueued int64 `json:"enqueued"`
	Written  int64 `json:"written"`
	Dropped  int64 `json:"dropped"`
}

type PersistenceStats interface {
	SnapshotPersistence() PersistenceSnapshot
}

func (s *Service) SetPersistenceStats(provider PersistenceStats) {
	if provider == nil {
		s.persistenceStats.Store(nil)
		return
	}
	s.persistenceStats.Store(&provider)
}

func (s *Service) SnapshotPersistence() (PersistenceSnapshot, bool) {
	provider := s.persistenceStats.Load()
	if provider == nil {
		return PersistenceSnapshot{}, false
	}
	return (*provider).SnapshotPersistence(), true
}

type SourceHealth struct {
	LastAttemptAt      time.Time  `json:"last_attempt_at"`
	LastSuccessAt      *time.Time `json:"last_success_at"`
	LastErrorAt        *time.Time `json:"last_error_at,omitempty"`
	LastError          string     `json:"last_error,omitempty"`
	CompletedIntervals int64      `json:"completed_intervals"`
	FailedIntervals    int64      `json:"failed_intervals"`

	mu sync.Mutex
}

func (h *SourceHealth) RecordSuccess(at time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.LastAttemptAt = at
	h.LastSuccessAt = timePointer(at)
	h.LastError = ""
	h.LastErrorAt = nil
	h.CompletedIntervals++
}

func (h *SourceHealth) RecordFailure(at time.Time, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.LastAttemptAt = at
	h.LastErrorAt = timePointer(at)
	h.LastError = err.Error()
	h.FailedIntervals++
}

func (h *SourceHealth) Snapshot() SourceHealth {
	h.mu.Lock()
	defer h.mu.Unlock()
	return SourceHealth{
		LastAttemptAt:      h.LastAttemptAt,
		LastSuccessAt:      timePointerFromPointer(h.LastSuccessAt),
		LastErrorAt:        timePointerFromPointer(h.LastErrorAt),
		LastError:          h.LastError,
		CompletedIntervals: h.CompletedIntervals,
		FailedIntervals:    h.FailedIntervals,
	}
}

func BuildCoverage(returned, total int64, truncated bool,
	earliest, latest, watermark *time.Time, persistence *PersistenceSnapshot,
	collectionErrors []TimeInterval, limitations []string) Coverage {
	var totalRows *int64
	if total >= 0 {
		totalRows = &total
	}
	coverage := Coverage{
		ReturnedRows:             returned,
		TotalRows:                totalRows,
		Truncated:                truncated,
		EarliestSampleAt:         timePointerFromPointer(earliest),
		LatestSampleAt:           timePointerFromPointer(latest),
		LatestPersistedAt:        timePointerFromPointer(watermark),
		CollectionErrorIntervals: int64(len(collectionErrors)),
		Limitations:              append([]string{}, limitations...),
	}
	if persistence != nil {
		coverage.PersistenceEnqueued = intPointer(persistence.Enqueued)
		coverage.PersistenceWritten = intPointer(persistence.Written)
		coverage.PersistenceDropped = intPointer(persistence.Dropped)
		coverage.Limitations = append(coverage.Limitations, "process_lifetime_not_historical_window_coverage")
	}
	return coverage
}

func timePointer(value time.Time) *time.Time {
	copy := value
	return &copy
}

func timePointerFromPointer(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	return timePointer(*value)
}

func intPointer(value int64) *int64 {
	copy := value
	return &copy
}
