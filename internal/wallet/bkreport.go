package wallet

// The report says, per class, what happened to the wallet's files, and
// lists the ones that were not saved by asset, not found first. It never
// says "pinned" about content outside the user's own accounts: a provider
// record shows only that a peer announced the content lately.

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/crypto2099/repinit/internal/backup"
	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/netutil"
)

// Advice is the words of the report that name what the reader can do next.
// The command's are in terms of its flags.
type Advice struct {
	// NotRun is said under BACKUP when the backup was not run.
	NotRun string
	// Other is said after the count of references listed for the user to
	// decide.
	Other string
	// OverSize names a backup that failed for being larger than expected.
	OverSize string
	// Plain puts a section of plain advice at the top of the report and
	// the technical sections after it.
	Plain bool
}

// commandAdvice is the advice the walletscan command gives. buildReport
// fills any empty field of its Advice from it.
func commandAdvice() Advice {
	return Advice{
		NotRun:   "Not run (-check-only).",
		Other:    "To back some up, run again with -other and a file of the references you want.",
		OverSize: "larger than the root block said, or over -max-size",
	}
}

func buildReport(p *bplan, checks map[string]*checkRec, sel *selection, rows []indexRow, m *manifest.Manifest, bres *backup.Result, dir string, adv Advice) string {
	def := commandAdvice()
	if adv.NotRun == "" {
		adv.NotRun = def.NotRun
	}
	if adv.Other == "" {
		adv.Other = def.Other
	}
	if adv.OverSize == "" {
		adv.OverSize = def.OverSize
	}
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }

	w("Wallet backup report, %s", time.Now().UTC().Format("2006-01-02 15:04 UTC"))
	w("Folder: %s", dir)
	w("")
	if adv.Plain {
		writeAdvice(&b, runOutcome(p, rows))
	}

	// Assets.
	saved := map[int]bool{}
	missed := map[int]bool{}
	hasRef := map[int]bool{}
	for i, r := range p.refs {
		if r.role == roleOther {
			continue
		}
		hasRef[r.asset] = true
		switch rows[i].Status {
		case stSaved, stInline, stWeb, stSameAsImage, stFolder, stNotFile:
			saved[r.asset] = true
		default:
			missed[r.asset] = true
		}
	}
	none := 0
	for i := range p.records {
		if !hasRef[i] {
			none++
		}
	}
	w("ASSETS")
	w("  %d assets in the scan.", len(p.records))
	w("  %d with every image, file and logo saved.", countIf(len(p.records), func(i int) bool { return saved[i] && !missed[i] }))
	w("  %d with some saved and some not.", countIf(len(p.records), func(i int) bool { return saved[i] && missed[i] }))
	w("  %d with none saved.", countIf(len(p.records), func(i int) bool { return !saved[i] && missed[i] }))
	w("  %d with no image, file or logo reference at all.", none)
	w("")

	// References by status.
	w("IMAGES, FILES AND LOGOS (one line per reference)")
	byStatus := map[string]int{}
	for i, r := range p.refs {
		if r.role != roleOther || r.chosen {
			byStatus[statusClass(rows[i].Status)]++
		}
	}
	writeCounts(&b, byStatus)
	w("")

	// Distinct content.
	w("DISTINCT CONTENT CHECKED (%d targets)", len(p.targets))
	who := map[string]int{}
	kinds := map[string]int{}
	var foundBytes int64
	for _, t := range p.targets {
		c := checks[t.Key]
		switch {
		case c == nil:
			who["not checked"]++
		case c.Limited:
			who["not answered: a gateway refused for coming too soon, could not be reached, or had a server error"]++
		case c.PathError != "":
			who["path not followed"]++
		case !c.Found:
			who["not found: "+routingClass(c)]++
		default:
			who["found: "+routingClass(c)]++
			kinds[c.Kind]++
			foundBytes += int64(c.DAGBytes)
		}
	}
	writeCounts(&b, who)
	w("  Kinds of what was found:")
	writeCounts(&b, kinds)
	w("  Size of everything found, by root blocks: %s.", human(foundBytes))
	w("")

	// Backup.
	w("BACKUP")
	if bres == nil {
		w("  %s", adv.NotRun)
	} else {
		w("  %d distinct CIDs to back up; %d already done, %d backed up now, %d failed, %d not reached.",
			len(sel.backup), bres.AlreadyDone, bres.BackedUp, bres.Failed, bres.Remaining)
		if bres.Stopped != nil {
			w("  Stopped early: %s", netutil.Clean(bres.Stopped.Error(), 200))
		}
		reasons := map[string]int{}
		m.View(func(m *manifest.Manifest) {
			for _, pp := range m.Pins {
				if pp.Backup != nil && pp.Backup.Status == manifest.BackupFailed && len(pp.Backup.Attempts) > 0 {
					reasons[failureClass(pp.Backup.Attempts, adv)]++
				}
			}
		})
		if len(reasons) > 0 {
			w("  Why backups failed:")
			writeCounts(&b, reasons)
		}
	}
	w("")

	// Types.
	w("TYPES OF THE NAMED FILES")
	types := map[string]int{}
	for _, r := range rows {
		// Only rows that wrote a file: a row that points at another
		// reference's file has no type of its own.
		if r.Status != stSaved && r.Status != stInline && r.Status != stWeb {
			continue
		}
		if r.File == "" || !strings.HasPrefix(r.File, mediaDirName+"/") {
			continue
		}
		switch {
		case r.Basis == "content":
			types["named from the content's own bytes"]++
		case r.Basis == "declared":
			types["named from the declared type (no signature to check)"]++
		default:
			types["type not known (.bin)"]++
		}
		if strings.Contains(r.TypeNote, "not what the content is") {
			types["declared type contradicted by the content"]++
		}
		if strings.Contains(r.TypeNote, "another type than declared") {
			types["content is another type than declared"]++
		}
		if r.Script {
			types["can run script when opened in a browser"]++
		}
	}
	writeCounts(&b, types)
	w("")

	// Listed for the user.
	listed, listedFound, listedExtra := 0, 0, 0
	var listedBytes int64
	seen := map[string]bool{}
	for _, r := range p.refs {
		if r.role != roleOther || r.chosen || r.class != "ipfs" || r.key == "" {
			continue
		}
		listed++
		if r.extra {
			listedExtra++
		}
		if c := checks[r.key]; c != nil && c.Found && !seen[r.key] {
			seen[r.key] = true
			listedFound++
			listedBytes += int64(c.DAGBytes)
		}
	}
	w("LISTED FOR YOU TO DECIDE (%s)", othersName)
	w("  %d IPFS references outside image, files and logo, %d of them in a CIP-68 datum's extra fields.", listed, listedExtra)
	w("  %d distinct ones found, %s in all. %s", listedFound, human(listedBytes), adv.Other)
	w("")

	// Lists, by asset.
	writeList(&b, "NOT FOUND", p, rows, func(s string) bool { return s == "not found" })
	writeList(&b, "NOT ANSWERED (the next run asks again)", p, rows, func(s string) bool { return strings.HasPrefix(s, "not answered") })
	writeList(&b, "PATH INTO A FOLDER NOT FOLLOWED", p, rows, func(s string) bool { return strings.HasPrefix(s, "path not followed") })
	writeList(&b, "BACKUP FAILED", p, rows, func(s string) bool { return s == stBackupFail || s == stNotRead })
	writeList(&b, "NOT BACKED UP YET", p, rows, func(s string) bool { return s == stNotBacked })
	writeList(&b, "LEFT OUT FOR SIZE", p, rows, func(s string) bool { return strings.HasPrefix(s, "left out") })
	writeList(&b, "NOT SAVED FOR OTHER REASONS", p, rows, func(s string) bool {
		return s == stUnreadable || s == stArweave || s == stWebFailed || s == stWebOff || s == stNoName || strings.HasPrefix(s, "not a file")
	})

	w("WHERE THINGS ARE")
	w("  %s/      the named files, <fingerprint>_<role>.<ext>", mediaDirName)
	w("  %s     every reference of every asset and what happened to it", indexName)
	w("  %s    references listed for you to decide", othersName)
	w("  %s/       one verified CAR per CID: your copy of last resort", manifest.CARDir)
	w("  %s/     the blocks the check fetched, the folder blocks on a path among them", blocksDirName)
	w("  %s   the check's answer for each target", checkName)
	return b.String()
}

func countIf(n int, f func(int) bool) int {
	c := 0
	for i := range n {
		if f(i) {
			c++
		}
	}
	return c
}

func writeCounts(b *strings.Builder, m map[string]int) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if m[keys[i]] != m[keys[j]] {
			return m[keys[i]] > m[keys[j]]
		}
		return keys[i] < keys[j]
	})
	for _, k := range keys {
		fmt.Fprintf(b, "  %6d  %s\n", m[k], k)
	}
}

// statusClass folds statuses that carry a size or reason into one class.
func statusClass(s string) string {
	for _, p := range []string{"left out", "path not followed", "not answered", "not a file or folder"} {
		if strings.HasPrefix(s, p) {
			return p
		}
	}
	return s
}

func routingClass(c *checkRec) string {
	switch {
	case c.Routing == nil && c.RoutingError != "":
		return "router failed"
	case c.Routing == nil:
		return "router not asked"
	}
	s := c.Routing
	switch {
	case len(s.Services) == 0 && s.Others == 0:
		return "nobody announces it"
	case len(s.Services) > 0 && s.Others == 0:
		return "announced by " + strings.Join(s.Services, " and ") + " only"
	case len(s.Services) > 0:
		return "announced by " + strings.Join(s.Services, " and ") + " and other nodes"
	}
	return "announced by other nodes only"
}

// failureClass names why a backup failed, from the most telling attempt: a
// transfer cut off, a stall, a server error, an incomplete DAG, a not-found,
// in that order, with a refusal for rate named only when every source asked
// refused. What the check kept is not a source that answered.
func failureClass(at []manifest.Attempt, adv Advice) string {
	a, ok := tellingAttempt(at, adv)
	if !ok {
		return "other: "
	}
	class, _ := attemptClass(a.Error, adv)
	if class == "" {
		return "the gateway refused for coming too soon"
	}
	return class
}

// tellingAttempt picks the attempt that says most about why a backup
// failed: the best ranked of the attempts that are not refusals for rate,
// else the last refusal, else the last attempt of any source. The check's
// own blocks are skipped unless nothing else was tried.
func tellingAttempt(at []manifest.Attempt, adv Advice) (manifest.Attempt, bool) {
	var best, lastRefusal, last manifest.Attempt
	bestRank, haveBest, haveRefusal, haveLast := 99, false, false, false
	for _, a := range at {
		if a.Source == (localSource{}).Name() {
			continue
		}
		last, haveLast = a, true
		class, rank := attemptClass(a.Error, adv)
		if class == "" {
			lastRefusal, haveRefusal = a, true
			continue
		}
		if rank < bestRank {
			best, bestRank, haveBest = a, rank, true
		}
	}
	switch {
	case haveBest:
		return best, true
	case haveRefusal:
		return lastRefusal, true
	case haveLast:
		return last, true
	case len(at) > 0:
		return at[len(at)-1], true
	}
	return manifest.Attempt{}, false
}

// attemptClass names what one attempt's error says, with its rank, lowest
// first. A refusal for rate has no class. An error nothing else matches is
// named by its cause alone, the text before the first "; ", so the blocks
// kept and the block that did not come never split a class.
func attemptClass(msg string, adv Advice) (string, int) {
	e := strings.ToLower(msg)
	switch {
	case strings.Contains(e, "cut the transfer off") || strings.Contains(e, "held no more of this file"):
		return "the gateway cut the transfer off partway", 0
	case strings.Contains(e, "too many requests") || strings.Contains(e, "limiting"):
		return "", 0
	case strings.Contains(e, "stalled") || strings.Contains(e, "no answer within"):
		return "the transfer stalled or got no answer", 1
	case strings.Contains(e, "http 404") || strings.Contains(e, "http 504") || strings.Contains(e, "could not find"):
		return "the gateway could not find it this time", 4
	case strings.Contains(e, "(http 5") || strings.Contains(e, "could not be reached"):
		return "the gateway had a server error or could not be reached", 2
	case strings.Contains(e, "missing") || strings.Contains(e, "incomplete") || strings.Contains(e, "not complete"):
		return "the gateway's CAR ended before the DAG was complete", 3
	case strings.Contains(e, "limit") || strings.Contains(e, "too large") || strings.Contains(e, "more data than"):
		return adv.OverSize, 5
	case strings.Contains(e, "larger than 2 mib"):
		return "a block over 2 MiB", 5
	}
	cause, _, _ := strings.Cut(msg, "; ")
	return "other: " + netutil.Clean(cause, 80), 6
}

func writeList(b *strings.Builder, title string, p *bplan, rows []indexRow, match func(string) bool) {
	type entry struct{ asset, line string }
	var es []entry
	for i, r := range p.refs {
		if r.role == roleOther && !r.chosen {
			continue
		}
		row := rows[i]
		if !match(row.Status) {
			continue
		}
		rec := p.records[r.asset]
		name := netutil.Clean(rec.Name, 60)
		if name == "" {
			name = netutil.Clean(rec.AssetNameText, 60)
		}
		line := fmt.Sprintf("    %-8s %s", roleLabel(r), netutil.Clean(row.Reference, 120))
		if row.Status != "not found" {
			line += "\n             " + netutil.Clean(row.Status, 160)
		}
		if row.Note != "" {
			line += " (" + netutil.Clean(row.Note, 160) + ")"
		}
		es = append(es, entry{asset: fmt.Sprintf("  %s  %s", rec.Fingerprint, name), line: line})
	}
	if len(es) == 0 {
		return
	}
	fmt.Fprintf(b, "%s (%d)\n", title, len(es))
	last := ""
	for _, e := range es {
		if e.asset != last {
			b.WriteString(e.asset + "\n")
			last = e.asset
		}
		b.WriteString(e.line + "\n")
	}
	b.WriteString("\n")
}

func roleLabel(r bref) string {
	switch r.role {
	case roleFile:
		return fmt.Sprintf("file %d", r.n)
	case roleOther:
		return "other"
	}
	return r.role
}

func writeReport(dir, rep string) error {
	path := filepath.Join(dir, reportName)
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(rep), 0o644); err != nil {
		return err
	}
	return fsutil.Rename(tmp, path)
}
