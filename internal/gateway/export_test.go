package gateway

import (
	"net/http"
	"time"
)

// RetryAfter reads a Retry-After header.
func RetryAfter(v string, now time.Time) time.Duration { return retryAfter(v, now) }

// Refuse records a refusal as a request refused just now would, and returns
// how long the gateway is left alone after it.
func (g *Client) Refuse(retryAfter time.Duration) time.Duration {
	now := time.Now()
	g.refused(g.GiveTurn(), retryAfter, false, now)
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.rest.Sub(now)
}

// Answered records an answer other than a refusal.
func (g *Client) Answered() { g.answered(http.StatusOK) }

const (
	MaxPause  = maxPause
	MaxRest   = maxRest
	FileShare = fileShare
)

// GiveTurn hands out a turn as a request's start would, without any pacing,
// and returns its number.
func (g *Client) GiveTurn() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.turns++
	return g.turns
}

// RefuseTurn records a refusal of the request that had turn seq, and
// reports whether it was news: whether it counted among the refusals in a
// row, which only a fresh refusal does.
func (g *Client) RefuseTurn(seq uint64) (news bool) {
	g.mu.Lock()
	before := g.inRow
	g.mu.Unlock()
	g.refused(seq, 0, false, time.Now())
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.inRow != before
}
