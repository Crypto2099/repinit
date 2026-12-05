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
	NotFound int // in another state, tried, not backed up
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

// DestCounts says how many backed-up CIDs are pinned at one destination.
type DestCounts struct {
	Dest manifest.Destination
	// Label names the destination for the user.
	Label    string
	BackedUp int // CIDs with a verified backup
	OK       int // pinned there, read back and verified
	Failed   int
	NotTried int
	// FailedPins lists the failures, in manifest order.
	FailedPins []*manifest.Pin
}

// Destinations counts each destination the backups have been pinned at.
func Destinations(m *manifest.Manifest) []DestCounts {
	var out []DestCounts
	m.View(func(m *manifest.Manifest) {
		nodes := 0
		for _, d := range m.Destinations {
			if d.Kind == manifest.KindKubo {
				nodes++
			}
		}
		for _, d := range m.Destinations {
			dc := DestCounts{Dest: *d, Label: destLabel(*d, nodes)}
			for _, p := range m.Pins {
				if Categorize(p) != CatBackedUp {
					continue
				}
				dc.BackedUp++
				switch r := p.Restores[d.ID]; {
				case r != nil && r.Status == manifest.RestoreOK:
					dc.OK++
				case r != nil && r.Status == manifest.RestoreFailed:
					dc.Failed++
					dc.FailedPins = append(dc.FailedPins, p)
				default:
					dc.NotTried++
				}
			}
			out = append(out, dc)
		}
	})
	return out
}

// destLabel names a destination for the user. One node is "your IPFS
// node"; several are told apart by the end of their peer IDs.
func destLabel(d manifest.Destination, nodes int) string {
	if d.Kind == manifest.KindFilebase {
		return "Filebase"
	}
	if d.Kind != manifest.KindKubo {
		return d.ID
	}
	if nodes <= 1 {
		return "your IPFS node"
	}
	peer := strings.TrimPrefix(d.ID, manifest.KindKubo+":")
	return "your IPFS node ending " + peer[max(0, len(peer)-6):]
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
		w("  Not pinned, not backed up:    %d\n", c.NotFound)
	}
	if c.NotTried > 0 {
		w("  Not tried yet:                %d\n", c.NotTried)
	}
	dests := Destinations(m)
	pinnedSomewhere, hosted := false, false
	for _, dc := range dests {
		w("  %-30s%d of %d backed up\n", "Pinned on "+dc.Label+":", dc.OK, dc.BackedUp)
		pinnedSomewhere = pinnedSomewhere || dc.OK > 0
		// A node's advice to also use a service is left out only when
		// Filebase holds every backed-up CID.
		hosted = hosted || (dc.Dest.Kind == manifest.KindFilebase && dc.OK > 0 && dc.OK == dc.BackedUp)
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
		w("  - When it asks for your project ID, enter it rather than pressing Enter.\n")
		w("    Until Blockfrost closes, the program can then also rebuild files from\n")
		w("    Blockfrost's own download.\n")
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
		w("NOT PINNED AT BLOCKFROST, AND NOT BACKED UP (%d)\n", len(notFound))
		w("  Blockfrost lists these, but not as pinned, and there is no checked copy\n")
		w("  of them on this computer. The reason for each is below. If they matter to\n")
		w("  you, run the program again later, or check whether you have the original\n")
		w("  files.\n\n")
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
		if !pinnedSomewhere {
			w("  These copies are on this computer only. Marketplaces and wallets still\n")
			w("  load your files from IPFS, so the content also needs pinning with a\n")
			w("  service, such as Filebase, or on an IPFS node that stays online. Run\n")
			w("  this program again and answer yes when it offers Filebase or an IPFS\n")
			w("  node. It pins them from these files.\n\n")
		}
	}

	for _, dc := range dests {
		w("PINNED ON %s (%d of %d)\n", strings.ToUpper(dc.Label), dc.OK, dc.BackedUp)
		if dc.Dest.Kind == manifest.KindKubo {
			w("  Node ID: %s\n", strings.TrimPrefix(dc.Dest.ID, manifest.KindKubo+":"))
		}
		if dc.Dest.Address != "" {
			w("  Last reached at %s on %s.\n", dc.Dest.Address, dc.Dest.LastUsed.Local().Format("2 January 2006 at 15:04"))
		}
		filebase := dc.Dest.Kind == manifest.KindFilebase
		if filebase {
			w("  Each CID counted here was pinned in your Filebase bucket, then read\n")
			w("  back from Filebase and checked block by block.\n\n")
		} else {
			w("  Each CID counted here was pinned on the node, then read back from it\n")
			w("  and checked block by block.\n\n")
		}
		if dc.NotTried > 0 && filebase {
			w("  Not pinned there yet: %d. Run this program again and enter your\n", dc.NotTried)
			w("  Filebase token to pin them.\n\n")
		} else if dc.NotTried > 0 {
			w("  Not pinned there yet: %d. Run this program again while the node is\n", dc.NotTried)
			w("  running to pin them.\n\n")
		}
		if dc.Failed > 0 {
			w("  Could not be pinned there (%d). Run the program again to retry them.\n", dc.Failed)
			w("  The reason for each is below.\n\n")
			for _, p := range dc.FailedPins {
				w("  %s%s\n    %s\n\n", p.CID, label(p), p.Restores[dc.Dest.ID].Error)
			}
		}
		switch {
		case dc.OK > 0 && filebase:
			w("  Filebase keeps these files online, so marketplaces and wallets can load\n")
			w("  them without your computer. Keep the backup folder as well: it is your\n")
			w("  own copy.\n\n")
		case dc.OK > 0 && hosted:
			w("  Your node keeps these files, but marketplaces and wallets can load them\n")
			w("  from it only while it is running and can be reached from the internet.\n")
			w("  Keep the backup folder either way.\n\n")
		case dc.OK > 0:
			w("  Your node keeps these files, but marketplaces and wallets can load them\n")
			w("  from it only while it is running and can be reached from the internet.\n")
			w("  To keep them visible when it is not, also pin them with a service such\n")
			w("  as Filebase: run this program again and answer yes when it offers\n")
			w("  Filebase. Keep the backup folder either way.\n\n")
		}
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
