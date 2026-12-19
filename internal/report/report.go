// Package report writes the plain-language summary of a run: what was found,
// what is safe, and every CID that is not, with what the user can do.
package report

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
	// NotSent were not sent there, because the destination cannot take
	// them by any route this version offers or the user kept them out.
	NotSent  int
	NotTried int
	// FailedPins lists the failures, and NotSentPins those not sent, in
	// manifest order.
	FailedPins  []*manifest.Pin
	NotSentPins []*manifest.Pin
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
				case r != nil && r.Status == manifest.RestoreNotSent:
					dc.NotSent++
					dc.NotSentPins = append(dc.NotSentPins, p)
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
	switch d.Kind {
	case manifest.KindFilebase:
		return "Filebase"
	case manifest.KindPinata:
		return "Pinata"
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
	pinnedSomewhere, services := false, 0
	for _, dc := range dests {
		notSent := ""
		if dc.NotSent > 0 {
			notSent = fmt.Sprintf(" (%d not sent there)", dc.NotSent)
		}
		w("  %-30s%d of %d backed up%s\n", "Pinned on "+dc.Label+":", dc.OK, dc.BackedUp, notSent)
		pinnedSomewhere = pinnedSomewhere || dc.OK > 0
		if manifest.Hosted(dc.Dest.Kind) {
			services++
		}
	}
	// A node's advice to also use a service is left out only when every
	// backed-up CID is checked on at least one pinning service.
	offService := offServices(m)
	hosted := services > 0 && len(offService) == 0 && c.BackedUp > 0
	if services > 0 {
		w("  %-30s%d of %d backed up\n", "On a pinning service:", c.BackedUp-len(offService), c.BackedUp)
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
			w("  service, such as Filebase or Pinata, or on an IPFS node that stays\n")
			w("  online. Run this program again and answer yes when it offers Filebase,\n")
			w("  Pinata or an IPFS node. It pins them from these files.\n\n")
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
		service := manifest.Hosted(dc.Dest.Kind)
		switch dc.Dest.Kind {
		case manifest.KindFilebase:
			w("  Each CID counted here was pinned in your Filebase bucket, then read\n")
			w("  back from Filebase and checked block by block.\n\n")
		case manifest.KindPinata:
			w("  Each CID counted here is in your Pinata account under its original\n")
			w("  CID, whether this program uploaded it or it was there already, and\n")
			w("  was read back through your Pinata gateway and checked.\n\n")
		default:
			w("  Each CID counted here was pinned on the node, then read back from it\n")
			w("  and checked block by block.\n\n")
		}
		switch {
		case dc.NotTried == 0:
		case dc.Dest.Kind == manifest.KindFilebase:
			w("  Not pinned there yet: %d. Run this program again and enter your\n", dc.NotTried)
			w("  Filebase token to pin them.\n\n")
		case dc.Dest.Kind == manifest.KindPinata:
			w("  Not pinned there yet: %d. Run this program again and enter your\n", dc.NotTried)
			w("  Pinata key to pin them.\n\n")
		default:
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
		if dc.NotSent > 0 {
			notSentSection(w, m, dests, dc)
		}
		switch {
		case dc.OK > 0 && service:
			w("  %s keeps these files online, so marketplaces and wallets can load\n", dc.Label)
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
			w("  as Filebase or Pinata: run this program again and answer yes when it offers\n")
			w("  Filebase or Pinata. Keep the backup folder either way.\n\n")
		}
	}

	if services > 0 && len(offService) > 0 {
		w("ON NO PINNING SERVICE (%d)\n", len(offService))
		w("  No pinning service this program used holds a checked copy of these. They\n")
		w("  are in the backup folder, and on your IPFS node where it says so, but\n")
		w("  marketplaces and wallets can load them only from wherever else they are\n")
		w("  pinned. The sections above say why each is not on a service.\n\n")
		for _, p := range offService {
			where := "on disk only"
			if on := pinnedOn(m, dests, p, false); on != "" {
				where = "on " + on
			}
			w("  %s%s  (%s)\n", p.CID, label(p), where)
		}
		w("\n")
	}
	return b.String()
}

// offServices lists the backed-up CIDs no pinning service holds a checked
// copy of, in manifest order.
func offServices(m *manifest.Manifest) []*manifest.Pin {
	var out []*manifest.Pin
	m.View(func(m *manifest.Manifest) {
		for _, p := range m.Pins {
			if Categorize(p) != CatBackedUp {
				continue
			}
			on := false
			for id, r := range p.Restores {
				d := m.Destination(id)
				on = on || (d != nil && manifest.Hosted(d.Kind) && r.Status == manifest.RestoreOK)
			}
			if !on {
				out = append(out, p)
			}
		}
	})
	return out
}

// pinnedOn names the destinations other than a pinning service (or, with
// services, only the pinning services) that hold a checked copy of p.
func pinnedOn(m *manifest.Manifest, dests []DestCounts, p *manifest.Pin, services bool) string {
	var names []string
	m.View(func(*manifest.Manifest) {
		for _, dc := range dests {
			if manifest.Hosted(dc.Dest.Kind) != services {
				continue
			}
			if r := p.Restores[dc.Dest.ID]; r != nil && r.Status == manifest.RestoreOK {
				names = append(names, dc.Label)
			}
		}
	})
	return strings.Join(names, " and ")
}

// notSentReasons are the reasons a CID is not sent, in the order the
// report groups them.
var notSentReasons = []string{
	manifest.NotSentNoRoom, manifest.NotSentLarge, manifest.NotSentUserChoice,
	manifest.NotSentNotFile, manifest.NotSentNoProfile, manifest.NotSentProfileStopped,
}

// notSentSection lists the CIDs not sent to dc, grouped by reason, with
// what the user can do about each group.
func notSentSection(w func(string, ...any), m *manifest.Manifest, dests []DestCounts, dc DestCounts) {
	w("  Not sent there (%d). Nothing was sent for these, so none of them counts\n", dc.NotSent)
	w("  as failed. A later run looks at them again. Grouped by reason:\n\n")
	groups := map[string][]*manifest.Pin{}
	m.View(func(*manifest.Manifest) {
		for _, p := range dc.NotSentPins {
			why := p.Restores[dc.Dest.ID].Reason
			if !slices.Contains(notSentReasons, why) {
				why = ""
			}
			groups[why] = append(groups[why], p)
		}
	})
	for _, why := range append(slices.Clone(notSentReasons), "") {
		ps := groups[why]
		if len(ps) == 0 {
			continue
		}
		w("  %s (%d)\n", notSentTitle(why), len(ps))
		w("%s\n\n", indent(wrap(notSentAdvice(why, dc.Label), 72), "    "))
		for _, p := range ps {
			extra := ""
			if on := pinnedOn(m, dests, p, true); on != "" {
				extra = "  (pinned on " + on + ")"
			}
			w("    %s%s%s\n", p.CID, label(p), extra)
			if why == "" {
				m.View(func(*manifest.Manifest) { w("      %s\n", p.Restores[dc.Dest.ID].Error) })
			}
		}
		w("\n")
	}
}

func notSentTitle(why string) string {
	switch why {
	case manifest.NotSentNoRoom:
		return "No room left on the free plan"
	case manifest.NotSentLarge:
		return "Files over 100 MB"
	case manifest.NotSentUserChoice:
		return "Files over 100 MB you chose to keep out"
	case manifest.NotSentNotFile:
		return "Folders, and other content that is not a single file"
	case manifest.NotSentNoProfile:
		return "Files made with settings the upload does not offer"
	case manifest.NotSentProfileStopped:
		return "Files held back after an upload came back under another CID"
	}
	return "Other reasons"
}

// pinByCID is what the report says about content Pinata's upload cannot
// take.
const pinByCID = "Pinata can take these only by \"pin by CID\", which needs a paid Pinata plan and which this version of the program does not do yet."

// notSentAdvice says, in one paragraph, why a group was not sent to the
// destination called label and what the user can do.
func notSentAdvice(why, label string) string {
	keep := "If one of them can no longer be found on IPFS later, pin that one on its own, or serve them from an IPFS node of your own."
	switch why {
	case manifest.NotSentNoRoom:
		return "Your Pinata account is on the free plan, which holds 500 files and 1 GB, and these did not fit. Files Blockfrost lists as pinned went first. " +
			"A paid plan holds more: Pinata's Picnic plan was $20 a month for 1 TB and 5 million files on its pricing page, read 9 December 2026. " +
			"Filebase's free plan is another place for them. They are safe in the backup folder."
	case manifest.NotSentLarge:
		return "This version of the program sends " + label + " files of up to 100 MB only. The backup folder keeps them. " + keep
	case manifest.NotSentUserChoice:
		return "You chose to keep these in the backup folder only. " + keep +
			" To pin them here after all, run the program again and answer yes when it asks about files over 100 MB."
	case manifest.NotSentNotFile:
		return "Pinata's upload takes one file at a time. " + pinByCID + " They are safe in the backup folder."
	case manifest.NotSentNoProfile:
		return "Pinata's upload would give these files another CID, which would break every link to them, so they were not sent. " +
			pinByCID + " They are safe in the backup folder."
	case manifest.NotSentProfileStopped:
		return "Earlier in the same run, Pinata gave another file a different CID than its original with the upload setting these files need, " +
			"so no more files were sent with that setting. The failed file is listed with the failures above. " +
			"Running the program again sends these again. They are safe in the backup folder."
	}
	return "The reason for each is below. They are safe in the backup folder."
}

// wrap breaks s into lines of at most width characters, between words.
func wrap(s string, width int) string {
	var b strings.Builder
	n := 0
	for _, word := range strings.Fields(s) {
		switch {
		case n == 0:
		case n+1+len(word) > width:
			b.WriteByte('\n')
			n = 0
		default:
			b.WriteByte(' ')
			n++
		}
		b.WriteString(word)
		n += len(word)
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
