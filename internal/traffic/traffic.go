// Package traffic (#752) computes the per-request traffic-shape features
// the data flywheel needs: prompt identity (sha256), length bucket,
// request params, session id, and a prefix-overlap signal vs the session's
// previous prompt (prefix-reuse / acceptance-prediction input).
//
// Privacy: only the sha256 and derived metrics leave this package by
// default; content retention is a separate opt-in concern (capture plane).
// The overlap store keeps only a bounded head slice of each session's last
// prompt, never the full text.
package traffic

import (
    "crypto/sha256"
    "encoding/hex"
    "strings"
    "sync"
)

// HeadKeep is the prefix length (bytes) retained per session for the
// longest-common-prefix overlap metric. O(HeadKeep) compare per request —
// no full-prompt rescan (issue acceptance R2).
const HeadKeep = 2048

// MaxSessions bounds the session store; evicted sessions restart overlap
// tracking (ratio -1 for their next request). Fixed-size map with cheap
// random eviction is enough: sessions are high-cardinality but the metric
// is advisory.
const MaxSessions = 8192

// RequestParams are the request-parameter dimensions stamped per request
// (issue R1) for routing analysis.
type RequestParams struct {
    MaxTokens   int
    Temperature float64
    Stream      bool
    ToolsCount  int
}

// Features is the R1+R2 feature set for one request.
type Features struct {
    PromptSHA256  string  `json:"prompt_sha256,omitempty"`
    LengthBucket  string  `json:"length_bucket,omitempty"`
    MaxTokens     int     `json:"max_tokens,omitempty"`
    Temperature   float64 `json:"temperature,omitempty"`
    Stream        bool    `json:"stream,omitempty"`
    ToolsCount    int     `json:"tools_count,omitempty"`
    SessionID     string  `json:"session_id,omitempty"`
    // PrefixOverlap is the longest-common-prefix ratio vs the session's
    // previous prompt, 0..1. Negative (-1) when no prior prompt exists for
    // the session (first request or evicted) — never confuse "no history"
    // with "no overlap".
    PrefixOverlap float64 `json:"prefix_overlap"`
}

// Bucket classifies a token count (issue R1 buckets).
func Bucket(tokens int) string {
    switch {
    case tokens < 512:
        return "<512"
    case tokens < 2048:
        return "512-2k"
    case tokens < 8192:
        return "2k-8k"
    case tokens < 32768:
        return "8k-32k"
    default:
        return "32k+"
    }
}

// Store keeps the per-session previous-prompt head for the overlap metric.
type Store struct {
    mu       sync.Mutex
    sessions map[string]sessionHead
}

type sessionHead struct {
    head    []byte
    fullLen int
}

func NewStore() *Store {
    return &Store{sessions: make(map[string]sessionHead)}
}

// Compute derives the feature set for one generation request and updates
// the session overlap state. prompt is the rendered text content; an empty
// sessionID skips the overlap signal.
func (s *Store) Compute(prompt string, p RequestParams, sessionID string) Features {
    sum := sha256.Sum256([]byte(prompt))
    f := Features{
        PromptSHA256:  hex.EncodeToString(sum[:]),
        LengthBucket:  Bucket(len(prompt) / 4), // token estimate, matches fallback counting
        MaxTokens:     p.MaxTokens,
        Temperature:   p.Temperature,
        Stream:        p.Stream,
        ToolsCount:    p.ToolsCount,
        SessionID:     sessionID,
        PrefixOverlap: -1,
    }
    if sessionID == "" || s == nil {
        return f
    }

    s.mu.Lock()
    if len(s.sessions) >= MaxSessions {
        // Cheap eviction: drop an arbitrary entry (map iteration order).
        for k := range s.sessions {
            delete(s.sessions, k)
            break
        }
    }
    prev, ok := s.sessions[sessionID]
    if ok && len(prev.head) > 0 {
        f.PrefixOverlap = overlapRatio([]byte(prompt), prev.head, prev.fullLen)
    }
    head := prompt
    if len(head) > HeadKeep {
        head = head[:HeadKeep]
    }
    s.sessions[sessionID] = sessionHead{head: []byte(head), fullLen: len(prompt)}
    s.mu.Unlock()
    return f
}

// overlapRatio computes longest-common-prefix(prompt, prevHead) normalized
// by the smaller of the two full prompt lengths. The stored head bounds the
// scan; overlap beyond HeadKeep bytes reads as full overlap.
func overlapRatio(prompt []byte, prevHead []byte, prevFullLen int) float64 {
    n := len(prompt)
    if len(prevHead) < n {
        n = len(prevHead)
    }
    common := 0
    for common < n && prompt[common] == prevHead[common] {
        common++
    }
    denom := len(prompt)
    if prevFullLen > 0 && prevFullLen < denom {
        denom = prevFullLen
    }
    if denom <= 0 {
        return 0
    }
    return float64(common) / float64(denom)
}

// NormalizeSessionID picks the session anchor: explicit session header
// first, then the request-log chat id, then space id (issue R2 anchors on
// existing session affinity keys).
func NormalizeSessionID(sessionHeader, chatID, spaceID string) string {
    switch {
    case strings.TrimSpace(sessionHeader) != "":
        return strings.TrimSpace(sessionHeader)
    case strings.TrimSpace(chatID) != "":
        return strings.TrimSpace(chatID)
    default:
        return strings.TrimSpace(spaceID)
    }
}
