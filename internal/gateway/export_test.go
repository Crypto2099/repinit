package gateway

import "time"

// RetryAfter reads a Retry-After header.
func RetryAfter(v string, now time.Time) time.Duration { return retryAfter(v, now) }

// Refuse records a refusal as a request refused just now would, and returns
// how long the gateway is left alone after it.
func (g *Client) Refuse(retryAfter time.Duration) time.Duration {
	now := time.Now()
	g.refused(now, retryAfter, false, now)
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.rest.Sub(now)
}

// Answered records an answer other than a refusal.
func (g *Client) Answered() { g.answered() }

const (
	MaxPause  = maxPause
	MaxRest   = maxRest
	FileShare = fileShare
)
