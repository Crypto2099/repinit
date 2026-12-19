package wizard

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/manifest"
)

// runMode is what a run backs up.
type runMode int

const (
	modeBlockfrost runMode = iota + 1
	modeWallet
	modePolicy
)

// folderKind is what a working folder holds.
type folderKind int

const (
	folderNew folderKind = iota
	folderBlockfrost
	folderWallet
	folderPolicy
	// folderTest holds a wallet backup that the unreleased walletscan
	// command made: a scan and wallet pins, with no record of what it backs
	// up.
	folderTest
)

// scanFile is the scan a token folder keeps; wallet.Session writes it.
const scanFile = "scan.jsonl"

// folderInfo is what readFolder found.
type folderInfo struct {
	kind folderKind
	src  *manifest.Source
}

// readFolder says what a folder holds, from its manifest and its files, in
// this order: the record of what it backs up; otherwise a listing from
// Blockfrost, or a pin in any state but wallet, means a Blockfrost folder
// (every folder an earlier version wrote); otherwise a scan or a pin in
// state wallet means a token folder with no record; otherwise it is new.
func readFolder(dir string, m *manifest.Manifest) folderInfo {
	if m.Source != nil {
		switch m.Source.Kind {
		case manifest.SourceBlockfrost:
			return folderInfo{folderBlockfrost, m.Source}
		case manifest.SourceWallet:
			return folderInfo{folderWallet, m.Source}
		case manifest.SourcePolicy:
			return folderInfo{folderPolicy, m.Source}
		}
	}
	var other, wallet bool
	m.View(func(m *manifest.Manifest) {
		for _, p := range m.Pins {
			if p.State == "wallet" {
				wallet = true
			} else {
				other = true
			}
		}
	})
	switch {
	case m.Inventory != nil || other:
		return folderInfo{kind: folderBlockfrost}
	case wallet:
		return folderInfo{kind: folderTest}
	}
	if _, err := os.Stat(filepath.Join(dir, scanFile)); err == nil {
		return folderInfo{kind: folderTest}
	}
	return folderInfo{kind: folderNew}
}

// peekFolder reads a folder's kind without locking or creating it.
func peekFolder(dir string) folderInfo {
	m, err := manifest.Open(dir)
	if err != nil {
		return folderInfo{}
	}
	return readFolder(dir, m)
}

func (k folderKind) mode() runMode {
	switch k {
	case folderBlockfrost:
		return modeBlockfrost
	case folderPolicy:
		return modePolicy
	}
	return modeWallet
}

// defaultFolders are the default folder names of the three modes.
var defaultFolders = map[runMode]string{
	modeBlockfrost: "blockfrost-ipfs-backup",
	modeWallet:     "repinit-wallet-backup",
	modePolicy:     "repinit-policy-backup",
}

// chooseMode asks what to back up. A folder given with -dir that already
// holds a backup answers it, and the wizard says so.
func chooseMode(u *UI, opt Options) (runMode, string, error) {
	def := modeBlockfrost
	foundDir := ""
	if opt.Dir != "" {
		if secretShape(opt.Dir) == notASecret || existingHexFolder(opt.Dir) {
			if f := peekFolder(resolveDir(opt.Dir)); f.kind != folderNew {
				u.Say("The folder you gave already holds %s, so this run continues it.", f.describeKind())
				return f.kind.mode(), "", nil
			}
		}
	} else {
		// A returning user presses Enter twice: the default is the mode of
		// the one default folder that holds a backup.
		found := 0
		for _, mode := range []runMode{modeBlockfrost, modeWallet, modePolicy} {
			if dir := defaultDirNamed(defaultFolders[mode]); peekFolder(dir).kind != folderNew {
				found++
				def, foundDir = peekFolder(dir).kind.mode(), dir
			}
		}
		if found != 1 {
			def, foundDir = modeBlockfrost, ""
		}
	}
	u.Say("What do you want to back up?")
	u.Say("  1. The files you pinned with Blockfrost IPFS. You need your Blockfrost IPFS")
	u.Say("     project ID.")
	u.Say("  2. The files of the tokens in a wallet: the images and files their metadata")
	u.Say("     points at. You need the wallet's address.")
	u.Say("  3. The files of every token of a policy, such as your NFT project's. You need")
	u.Say("     the policy ID.")
	for {
		a, err := u.Ask("Choose 1, 2 or 3", fmt.Sprint(int(def)))
		if err != nil {
			return 0, "", err
		}
		var mode runMode
		switch a {
		case "1":
			mode = modeBlockfrost
		case "2":
			mode = modeWallet
		case "3":
			mode = modePolicy
		default:
			// What was typed is not repeated.
			u.Say("Please type 1, 2 or 3.")
			continue
		}
		// The folder offered follows what the default folder holds, not the
		// mode's own name: a wallet saved under mode 3 is in the policy
		// folder.
		if mode == def {
			return mode, foundDir, nil
		}
		return mode, "", nil
	}
}

func (f folderInfo) describeKind() string {
	switch f.kind {
	case folderBlockfrost:
		return "a backup of Blockfrost IPFS pins"
	case folderWallet:
		return "a backup of a wallet's tokens"
	case folderPolicy:
		return "a backup of a policy's tokens"
	case folderTest:
		return "a backup of a wallet's tokens, made by a test version of this program"
	}
	return "nothing yet"
}

// chosen is the working folder a run uses, locked, with its manifest.
type chosen struct {
	dir  string
	lock *fsutil.Lock
	m    *manifest.Manifest
	info folderInfo
}

// chooseFolder asks for the working folder, locks it and reads what it holds
// before anything is written to it, so a folder that is turned down gets no
// log line. A folder that holds another kind of backup is not used, and an
// asked-for folder is asked for again, with the next free name offered.
func chooseFolder(u *UI, opt Options, mode runMode, def string) (*chosen, error) {
	if def == "" {
		def = defaultDirNamed(defaultFolders[mode])
	}
	for {
		dir, err := chooseDirAt(u, opt.Dir, def)
		if err != nil {
			return nil, err
		}
		lock, err := fsutil.TryLock(filepath.Join(dir, LockFileName))
		if err != nil {
			if errors.Is(err, fsutil.ErrLocked) {
				u.Say("Another copy of this program is already working in %s.", dir)
				u.Say("Let it finish, or close it, before starting another one in the same folder.")
			} else {
				u.Say("Cannot use the folder %s: %v", dir, err)
			}
			return nil, err
		}
		m, err := manifest.Open(dir)
		if err != nil {
			lock.Unlock()
			u.Say("Cannot read the earlier run in %s: %v", dir, err)
			return nil, err
		}
		info := readFolder(dir, m)
		ok, err := judgeFolder(u, mode, info)
		if err != nil || !ok {
			lock.Unlock()
			if err != nil {
				return nil, err
			}
			if opt.Dir != "" {
				return nil, errors.New("another folder is needed: run the program again with -dir naming one, or without -dir to choose one")
			}
			if peekFolder(def).kind != folderNew {
				def = nextFreeDir(def)
			}
			continue
		}
		return &chosen{dir: dir, lock: lock, m: m, info: info}, nil
	}
}

// judgeFolder says whether a run in the given mode may use a folder, telling
// the user what it holds when it may not or when it is a backup to continue.
// Nothing in the folder changes.
func judgeFolder(u *UI, mode runMode, f folderInfo) (bool, error) {
	switch {
	case f.kind == folderNew:
		return true, nil
	case mode == modeBlockfrost && f.kind == folderBlockfrost:
		return true, nil
	case mode == modeBlockfrost:
		u.Say("This folder holds %s. Each kind of backup needs a folder of its own.", f.describeKind())
		return false, nil
	case f.kind == folderBlockfrost:
		u.Say("This folder holds %s. Each kind of backup needs a folder of its own.", f.describeKind())
		return false, nil
	}
	u.Say("This folder holds %s.", f.describeSource())
	yes, err := u.YesNo("Continue with it?", true)
	if err != nil {
		return false, err
	}
	if !yes {
		u.Say("Each wallet or policy needs a folder of its own.")
	}
	return yes, nil
}

// describeSource says what a token folder backs up, for the user. A
// wallet's address is shown in its short form.
func (f folderInfo) describeSource() string {
	if f.kind == folderTest {
		return "a wallet backup made by a test version of this program"
	}
	s := f.src
	var what string
	if f.kind == folderPolicy {
		what = "the backup of the tokens of policy " + s.Policy
	} else {
		what = "the backup of the tokens of wallet " + shortAddress(s.Address)
	}
	switch {
	case s.ScannedAt.IsZero():
		return what + ", whose scan was not finished"
	case s.Assets == 1:
		return fmt.Sprintf("%s, scanned on %s: 1 token", what, s.ScannedAt.Local().Format("2 January 2006 at 15:04"))
	}
	return fmt.Sprintf("%s, scanned on %s: %s tokens", what, s.ScannedAt.Local().Format("2 January 2006 at 15:04"), thousands(s.Assets))
}

func thousands(n int) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// shortAddress is the form of an address shown on screen and written to the
// log.
func shortAddress(a string) string {
	if len(a) > 24 {
		return a[:14] + "..." + a[len(a)-6:]
	}
	return a
}

// nextFreeDir is the first of dir-2, dir-3 and so on that holds no backup.
func nextFreeDir(dir string) string {
	base := dir
	// A name already ending -N counts up from its base.
	if j := strings.LastIndex(base, "-"); j >= 0 {
		if n := base[j+1:]; n != "" && strings.Trim(n, "0123456789") == "" {
			base = base[:j]
		}
	}
	for i := 2; ; i++ {
		next := fmt.Sprintf("%s-%d", base, i)
		if peekFolder(next).kind == folderNew {
			return next
		}
	}
}

// syncRoot names the cloud sync service whose folder holds dir, or "".
func syncRoot(dir string) string {
	roots := map[string][]string{"OneDrive": nil}
	for _, e := range []string{"OneDrive", "OneDriveConsumer", "OneDriveCommercial"} {
		if v := os.Getenv(e); v != "" {
			roots["OneDrive"] = append(roots["OneDrive"], v)
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		roots["iCloud Drive"] = []string{filepath.Join(home, "Library", "Mobile Documents")}
	}
	for _, name := range []string{"OneDrive", "iCloud Drive"} {
		for _, r := range roots[name] {
			if within(dir, r) {
				return name
			}
		}
	}
	return ""
}

// within reports whether dir is root or below it. Windows and macOS file
// names are not case sensitive.
func within(dir, root string) bool {
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		dir, root = strings.ToLower(dir), strings.ToLower(root)
	}
	rel, err := filepath.Rel(root, dir)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// warnSynced says that a folder inside OneDrive or iCloud Drive would be
// uploaded there, and reports whether it did.
func warnSynced(u *UI, dir string) bool {
	svc := syncRoot(dir)
	if svc == "" {
		return false
	}
	u.Say("This folder is inside %s, which uploads what is saved in it. A backup", svc)
	u.Say("can be many gigabytes, and the upload would fill your %s storage. A", svc)
	u.Say("folder outside it, such as one directly in your user folder, avoids that.")
	return true
}

// syncedFolder warns about a folder inside a cloud sync folder and asks
// whether to choose another one.
func syncedFolder(u *UI, dir string) bool {
	if !warnSynced(u, dir) {
		return false
	}
	other, err := u.YesNo("Choose a different folder?", true)
	return err == nil && other
}
