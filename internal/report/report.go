// Package report writes the plain-language summary of a run: what was found,
// what is safe, and every CID that is not, with what the user can do.
package report

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/manifest"
)

// FileName is the report's name inside the working folder.
const FileName = "report.txt"

// Deadline is when Blockfrost closes its IPFS service.
var Deadline = time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)

// Counts are the headline numbers. Every CID Blockfrost has listed is backed
// up if its content can be found, whatever state Blockfrost gives it: a pin
// listed as queued can still have content on the network.
type Counts struct {
	Listed   int // CIDs in the latest listing
	All      int // every CID any listing has shown
	Pinned   int // in state pinned when last listed
	BackedUp int
	AtRisk   int // pinned at Blockfrost, tried, not backed up
	NotFound int // in another state, tried, not found anywhere
	NotTried int // never tried, or the run stopped first
	Gone     int // seen by an earlier listing, not in the latest
}

// Category is where a CID appears in the report.
type Category int

const (
	CatBackedUp Category = iota
	CatAtRisk
	CatNotFound
	CatNotTried
)

// Categorize places a CID. A verified backup counts whatever Blockfrost
// says about the pin now.
func Categorize(p *manifest.Pin) Category {
	switch {
	case p.Backup != nil && p.Backup.Status == manifest.BackupOK:
		return CatBackedUp
	case p.Backup != nil && p.Backup.Status == manifest.BackupFailed && p.State == "pinned":
		return CatAtRisk
	case p.Backup != nil && p.Backup.Status == manifest.BackupFailed:
		return CatNotFound
	}
	return CatNotTried
}

// Tally counts the manifest.
func Tally(m *manifest.Manifest) Counts {
	var c Counts
	m.View(func(m *manifest.Manifest) {
		for _, p := range m.Pins {
			c.All++
			if p.Gone {
				c.Gone++
			} else {
				c.Listed++
			}
			if p.State == "pinned" {
				c.Pinned++
			}
			switch Categorize(p) {
			case CatBackedUp:
				c.BackedUp++
			case CatAtRisk:
				c.AtRisk++
			case CatNotFound:
				c.NotFound++
			case CatNotTried:
				c.NotTried++
			}
		}
	})
	return c
}

// Build returns the report text. stopNote, if not empty, explains why the
// run ended early and when to run again.
func Build(m *manifest.Manifest, now time.Time, stopNote string) string {
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	c := Tally(m)

	w("Blockfrost IPFS backup report\n")
	w("Written %s (your local time)\n\n", now.Format("2 January 2006 at 15:04"))
	w("Backup folder: %s\n\n", m.Dir())

	w("SUMMARY\n")
	w("  CIDs listed at Blockfrost:    %d (%d of them in state pinned)\n", c.Listed, c.Pinned)
	if c.Gone > 0 {
		w("  No longer listed:             %d (an earlier run saw these; they are still covered)\n", c.Gone)
	}
	w("  Backed up and checked:        %d of %d\n", c.BackedUp, c.All)
	if c.AtRisk > 0 {
		w("  Pinned, but not backed up:    %d (at risk; listed first below)\n", c.AtRisk)
	}
	if c.NotFound > 0 {
		w("  Not pinned, and not found:    %d\n", c.NotFound)
	}
	if c.NotTried > 0 {
		w("  Not tried yet:                %d\n", c.NotTried)
	}
	w("\n")
	if stopNote != "" {
		w("THE RUN STOPPED EARLY\n%s\n\n", indent(stopNote, "  "))
	}

	var atRisk, notFound, notTried, ok []*manifest.Pin
	m.View(func(m *manifest.Manifest) {
		for _, p := range m.Pins {
			switch Categorize(p) {
			case CatBackedUp:
				ok = append(ok, p)
			case CatAtRisk:
				atRisk = append(atRisk, p)
			case CatNotFound:
				notFound = append(notFound, p)
			case CatNotTried:
				notTried = append(notTried, p)
			}
		}
	})

	if len(atRisk) > 0 {
		w("AT RISK: PINNED, BUT COULD NOT BE BACKED UP (%d)\n", len(atRisk))
		w("  Blockfrost lists these as pinned, and there is no copy of them on this\n")
		w("  computer. Blockfrost closes its IPFS service on %s, and after\n", Deadline.Format("2 January 2006"))
		w("  that they may be gone for good.\n\n")
		attempts(w, atRisk)
		w("  What you can do:\n")
		w("  - Run this program again. Public gateways sometimes find content on a\n")
		w("    later try, and every run retries what is still missing.\n")
		w("  - If you have IPFS Desktop, start it and answer yes when this program asks\n")
		w("    about an IPFS node. Your node may find content the gateways cannot.\n")
		w("  - A CID that is a folder cannot be rebuilt from Blockfrost's download. If\n")
		w("    you still have the original files, keep them safe.\n")
		w("  - Send this report to whoever supports you. It contains no keys.\n\n")
	}

	if len(notTried) > 0 {
		w("NOT TRIED YET (%d)\n", len(notTried))
		w("  Run this program again with the same backup folder to back these up.\n\n")
		for _, p := range notTried {
			w("  %s%s\n", p.CID, label(p))
		}
		w("\n")
	}

	if len(notFound) > 0 {
		w("NOT PINNED AT BLOCKFROST, AND NOT FOUND (%d)\n", len(notFound))
		w("  Blockfrost lists these, but not as pinned, and none of the places this\n")
		w("  program tried could find their content. If they matter to you, run the\n")
		w("  program again later, or check whether you have the original files.\n\n")
		attempts(w, notFound)
	}

	if len(ok) > 0 {
		w("BACKED UP AND CHECKED (%d)\n", len(ok))
		w("  Each file below holds the original blocks of one CID, checked block by\n")
		w("  block. These files are your copy of last resort: keep the backup folder,\n")
		w("  and keep a second copy of it somewhere else, such as an external drive.\n\n")
		for _, p := range ok {
			w("  %s%s\n    file: %s\n    from: %s\n", p.CID, label(p), filepath.FromSlash(p.Backup.CAR), p.Backup.Source)
		}
		w("\n")
		w("  These copies are on this computer only. Marketplaces and wallets still\n")
		w("  load your files from IPFS, so the content also needs pinning with a\n")
		w("  service, such as Filebase or Pinata, or on an IPFS node that stays\n")
		w("  online. This version of the program makes the backup; moving it to a\n")
		w("  pinning service comes in a later version, and it starts from these files.\n\n")
	}
	return b.String()
}

// label notes anything unusual about a CID: a Blockfrost state other than
// pinned, or that the latest listing no longer includes it.
func label(p *manifest.Pin) string {
	var parts []string
	if p.State != "pinned" {
		parts = append(parts, "Blockfrost state: "+p.State)
	}
	if p.Gone {
		parts = append(parts, "no longer in your Blockfrost list")
	}
	if len(parts) == 0 {
		return ""
	}
	return "  (" + strings.Join(parts, "; ") + ")"
}

func attempts(w func(string, ...any), ps []*manifest.Pin) {
	for _, p := range ps {
		w("  %s%s\n", p.CID, label(p))
		for _, a := range p.Backup.Attempts {
			w("    %s: %s\n", a.Source, a.Error)
		}
		w("\n")
	}
}

func indent(s, pre string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = pre + l
	}
	return strings.Join(lines, "\n")
}

// Write saves the report in the working folder and returns its path.
func Write(m *manifest.Manifest, text string) (string, error) {
	path := filepath.Join(m.Dir(), FileName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(text), 0o644); err != nil {
		return "", err
	}
	return path, fsutil.Rename(tmp, path)
}
