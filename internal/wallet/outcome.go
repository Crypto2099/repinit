package wallet

// What a finished run did, counted for the people who read about it: the
// wizard's closing screen and the plain advice at the top of report.txt.
// Files are counted once each, by the target they name.

import (
	"fmt"
	"sort"
	"strings"

	"github.com/crypto2099/repinit/internal/netutil"
)

// Big is one item over the size limit, for the wizard to name.
type Big struct {
	Name  string
	Bytes int64
}

// Largest lists up to n of the files and folders named by an image, file or
// logo that were found and are over limit, the largest first. A limit of 0
// lists none.
func (s *Session) Largest(n int, limit int64) []Big {
	if s.p == nil || limit <= 0 {
		return nil
	}
	var out []Big
	seen := map[string]bool{}
	for _, r := range s.p.refs {
		if r.role == roleOther || r.key == "" || seen[r.key] {
			continue
		}
		c := s.checks[r.key]
		if c == nil || !c.Found || c.DAGBytes <= uint64(limit) {
			continue
		}
		seen[r.key] = true
		rec := s.p.records[r.asset]
		name := netutil.Clean(rec.Name, 40)
		if name == "" {
			name = netutil.Clean(rec.AssetNameText, 40)
		}
		if name == "" {
			name = rec.Fingerprint
		}
		out = append(out, Big{Name: name, Bytes: satSize(c.DAGBytes)})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Bytes > out[j].Bytes })
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// Outcome counts what the run did. Tokens are counted by whether every
// image, file and logo of the token was saved; the rest are distinct files
// and folders, named by their targets.
type Outcome struct {
	Tokens int
	// Every, Some and None count tokens whose images, files and logos were
	// all saved, some saved, or none; NoFile those with none to save.
	Every, Some, None, NoFile int
	// Saved counts the files written under media/, Same the references to
	// content already saved for the token's image, Inline the ones saved
	// from the metadata itself, and Folders the folders and other content
	// kept as a CAR with no named file.
	Saved, Same, Inline, Folders int
	// Script counts the saved files that can run script when opened.
	Script int
	// NotFound, NotAnswered, PathNot, Failed and NotYet count the files
	// that were not saved, by why.
	NotFound, NotAnswered, PathNot, Failed, NotYet int
	// LeftOut counts the files left out for their size or, for DriveFull of
	// them, because the drive cannot hold a file so large.
	LeftOut, DriveFull int
	// Listed counts the files only referenced outside image, files and
	// logo that were not chosen.
	Listed int
	// Web and Arweave count the references to the web and to Arweave,
	// which are listed but not fetched.
	Web, Arweave int
	// Bigger counts the files an earlier run found larger than their first
	// block said and left out.
	Bigger int
}

func runOutcome(p *bplan, rows []indexRow) Outcome {
	o := Outcome{Tokens: len(p.records)}
	saved := map[int]bool{}
	missed := map[int]bool{}
	hasRef := map[int]bool{}
	by := map[string]map[string]bool{}
	add := func(class string, i int, r bref) {
		k := r.key
		if k == "" {
			k = fmt.Sprintf("ref %d", i)
		}
		if by[class] == nil {
			by[class] = map[string]bool{}
		}
		by[class][k] = true
	}
	if len(rows) != len(p.refs) {
		rows = make([]indexRow, len(p.refs))
	}
	for i, r := range p.refs {
		row := rows[i]
		if r.role == roleOther && !r.chosen {
			if r.class == "ipfs" && r.key != "" {
				add("listed", i, r)
			}
			continue
		}
		if r.role != roleOther {
			hasRef[r.asset] = true
		}
		st := row.Status
		switch {
		case st == stSaved || st == stInline || st == stWeb:
			add("saved", i, r)
			if st == stInline {
				add("inline", i, r)
			}
			if row.Script {
				add("script", i, r)
			}
		case st == stSameAsImage:
			add("same", i, r)
		case st == stFolder || st == stNotFile:
			add("folders", i, r)
		case st == "not found":
			add("notfound", i, r)
		case strings.HasPrefix(st, "not answered"):
			add("notanswered", i, r)
		case strings.HasPrefix(st, "path not followed"):
			add("pathnot", i, r)
		case st == stBackupFail || st == stNotRead:
			add("failed", i, r)
		case st == stNotBacked:
			add("notyet", i, r)
		case strings.HasPrefix(st, stBigger) && !strings.Contains(st, "format of this drive"):
			add("bigger", i, r)
		case strings.HasPrefix(st, "left out"):
			add("leftout", i, r)
			if strings.Contains(st, "too large for the format") {
				add("drive", i, r)
			}
		case st == stWebOff || st == stWebFailed:
			add("web", i, r)
		case st == stArweave:
			add("arweave", i, r)
		}
		if r.role == roleOther {
			continue
		}
		switch st {
		case stSaved, stInline, stWeb, stSameAsImage, stFolder, stNotFile:
			saved[r.asset] = true
		default:
			missed[r.asset] = true
		}
	}
	for i := range p.records {
		switch {
		case !hasRef[i]:
			o.NoFile++
		case saved[i] && !missed[i]:
			o.Every++
		case saved[i]:
			o.Some++
		default:
			o.None++
		}
	}
	n := func(k string) int { return len(by[k]) }
	o.Saved, o.Same, o.Inline, o.Folders = n("saved"), n("same"), n("inline"), n("folders")
	o.Script = n("script")
	o.NotFound, o.NotAnswered, o.PathNot, o.Failed, o.NotYet = n("notfound"), n("notanswered"), n("pathnot"), n("failed"), n("notyet")
	o.LeftOut, o.DriveFull, o.Listed = n("leftout"), n("drive"), n("listed")
	o.Web, o.Arweave = n("web"), n("arweave")
	o.Bigger = n("bigger")
	return o
}

// Outcome counts what the run did, after NameFiles.
func (s *Session) Outcome() Outcome {
	if s.p == nil {
		return Outcome{}
	}
	return runOutcome(s.p, s.rows)
}

// plainAdvice is the advice for a reader who ran the wizard and never saw
// a flag.
func plainAdvice() Advice {
	return Advice{
		Plain:    true,
		NotRun:   "Not run.",
		Other:    "To save some, run the program again with the same folder and answer yes to the question about them.",
		OverSize: "larger than the file's first block said it was",
	}
}

// PlainAdvice is the advice the wizard passes to Report.
func PlainAdvice() Advice { return plainAdvice() }

// files is a count of files in words.
func files(n int) string {
	if n == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", n)
}

// writeAdvice writes the plain "what you can do" section that opens the
// report of a run made through the wizard.
func writeAdvice(b *strings.Builder, o Outcome) {
	w := func(format string, a ...any) { fmt.Fprintf(b, format+"\n", a...) }
	w("WHAT YOU CAN DO")
	anything := false
	say := func(n int, lines ...string) {
		if n == 0 {
			return
		}
		anything = true
		for _, l := range lines {
			w("  %s", l)
		}
		w("")
	}
	say(o.NotFound,
		fmt.Sprintf("Not found anywhere on the IPFS network: %s. Nobody announced them and no public", files(o.NotFound)),
		"gateway had them. Ask the people behind the project for the original files, and keep",
		"any originals you have. Run the program again later with the same folder and answer",
		"yes when it asks \"Look for them again?\". Content sometimes comes back.")
	say(o.Web+o.Arweave,
		fmt.Sprintf("On the web or on Arweave, not saved: %s. This program saves files from IPFS only;", files(o.Web+o.Arweave)),
		"index.csv lists these addresses. They do not depend on Blockfrost or on IPFS.")
	say(o.NotAnswered+o.Failed+o.NotYet,
		fmt.Sprintf("Not saved this time: %s. A gateway was busy or could not be reached, or a", files(o.NotAnswered+o.Failed+o.NotYet)),
		"transfer broke off. Run the program again with the same folder. It asks again for",
		"these files only.")
	say(o.PathNot,
		fmt.Sprintf("Pointing into a folder that has no file of the name the token gives: %s. The folder", files(o.PathNot)),
		"was found, so running again will not change this. index.csv lists them. Ask the people",
		"behind the project.")
	say(o.Bigger,
		fmt.Sprintf("Larger than the file's first block says: %s. An earlier run stopped them at the", files(o.Bigger)),
		"size limit. To save them, run the program again with the same folder and answer yes to",
		"the question about large files.")
	say(o.LeftOut-o.DriveFull,
		fmt.Sprintf("Left out because of their size: %s. Run the program again with the same folder", files(o.LeftOut-o.DriveFull)),
		"and answer yes to the question about large files. For downloads and print files, answer",
		"yes to the question about them, and then yes to the one about those over 100 MB.")
	say(o.DriveFull,
		fmt.Sprintf("Left out because they are too large for the format of the drive this folder is on:"),
		fmt.Sprintf("%s. Choose a folder on a drive formatted as NTFS or exFAT to save them.", files(o.DriveFull)))
	say(o.Listed,
		fmt.Sprintf("Named by something other than a token's image, files or logo, such as a download or"),
		fmt.Sprintf("a print file, and not saved: %s. They are listed in others.csv. Run the program", files(o.Listed)),
		"again with the same folder and answer yes to the question about them to save them.")
	say(o.Script,
		fmt.Sprintf("Saved files that can run script when you open them in a browser (HTML and SVG files;"),
		fmt.Sprintf("index.csv marks them): %d. Opening one runs it, and lets it load whatever it", o.Script),
		"links to from the internet, which shows this computer's IP address to whoever the link",
		"names. Open them only if you trust the token.")
	if !anything {
		w("  Nothing is left to do for the files the program was asked to save.")
		w("")
	}
	w("  Keep the backup folder. Its cars folder holds the original IPFS blocks of every file,")
	w("  which a later version of this program can pin on a service for you.")
	w("")
	w("DETAILS (for support, and for anyone who wants to check)")
	w("")
}
