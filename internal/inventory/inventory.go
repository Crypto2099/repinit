// Package inventory is the stage that lists every pin at Blockfrost and
// records it in the manifest, whatever its state, so the report can account
// for all of them.
package inventory

import (
	"context"
	"strings"
	"time"

	"github.com/crypto2099/repinit/internal/blockfrost"
	"github.com/crypto2099/repinit/internal/manifest"
)

// Summary describes the listing.
type Summary struct {
	Total         int
	Pinned        int
	Other         map[string]int // count by state, for pins not in state pinned
	New           int            // not seen by an earlier run
	Gone          int            // seen by an earlier run, missing now
	PinnedBytes   int64          // sum of sizes of pinned CIDs
	LargestPinned int64
	// Unstable is set when every listing repeated a pin across pages. With
	// a fixed set of pins, a repeat means another pin was skipped, so the
	// list may be incomplete even after merging several listings.
	Unstable bool
	// EmptyKept is set when Blockfrost listed nothing although an earlier
	// run saw pins. The earlier pins are kept, not marked Gone.
	EmptyKept bool
}

// maxListings is how many times the list is fetched when pages overlap.
const maxListings = 3

// Run lists every pin and merges the list into m. Pins already in m keep
// their backup records; their Blockfrost details are refreshed. Pins an
// earlier run saw that are missing now are marked Gone but kept, and the
// backup still covers them.
//
// Pages are fetched one at a time, so a list that changes or is not stably
// ordered can repeat one pin and skip another. A repeat is detectable; when
// it happens the list is fetched again, up to three times, and the listings
// are merged.
func Run(ctx context.Context, bf *blockfrost.Client, m *manifest.Manifest, progress func(page, total int)) (Summary, error) {
	merged := map[string]blockfrost.Pin{}
	var order []string
	unstable := true
	for try := 0; try < maxListings && unstable; try++ {
		pins, err := bf.ListAll(ctx, progress)
		if err != nil {
			if len(order) > 0 {
				break // keep what earlier listings found
			}
			return Summary{}, err
		}
		unstable = false
		seen := map[string]bool{}
		for _, bp := range pins {
			c := strings.TrimSpace(bp.IPFSHash)
			if c == "" {
				continue
			}
			if seen[c] {
				unstable = true
				continue
			}
			seen[c] = true
			if _, ok := merged[c]; !ok {
				order = append(order, c)
			}
			merged[c] = bp
		}
	}

	sum := Summary{Other: map[string]int{}, Unstable: unstable}
	err := m.Update(func(m *manifest.Manifest) error {
		now := time.Now().UTC()
		for _, c := range order {
			bp := merged[c]
			p := m.Get(c)
			if p == nil {
				p = &manifest.Pin{CID: c, FirstSeen: now}
				m.Add(p)
				sum.New++
			}
			p.State = bp.State
			p.Size = int64(bp.Size)
			p.TimeCreated = int64(bp.TimeCreated)
			p.TimePinned = int64(bp.TimePinned)
			p.Filecoin = bp.Filecoin
			p.Gone = false
		}
		if len(order) == 0 && len(m.Pins) > 0 {
			sum.EmptyKept = true
		} else {
			for _, p := range m.Pins {
				if _, ok := merged[p.CID]; !ok && !p.Gone {
					p.Gone = true
					sum.Gone++
				}
			}
		}
		m.Inventory = &manifest.Inventory{CompletedAt: now, Count: len(order)}
		return nil
	})
	if err != nil {
		return sum, err
	}
	s := FromManifest(m)
	s.New, s.Gone, s.Unstable, s.EmptyKept = sum.New, sum.Gone, sum.Unstable, sum.EmptyKept
	return s, nil
}

// FromManifest summarizes the pins in m as last listed. Pins no longer
// listed are left out of the totals.
func FromManifest(m *manifest.Manifest) Summary {
	sum := Summary{Other: map[string]int{}}
	m.View(func(m *manifest.Manifest) {
		for _, p := range m.Pins {
			if p.Gone {
				continue
			}
			sum.Total++
			if p.State == "pinned" {
				sum.Pinned++
				sum.PinnedBytes += p.Size
				sum.LargestPinned = max(sum.LargestPinned, p.Size)
			} else {
				sum.Other[p.State]++
			}
		}
	})
	return sum
}
