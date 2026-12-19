package wizard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/testutil"
)

func setHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

func openManifest(t *testing.T, dir string) *manifest.Manifest {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestReadFolderTellsTheKindsApart(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string, m *manifest.Manifest)
		want  folderKind
	}{
		{"new", func(*testing.T, string, *manifest.Manifest) {}, folderNew},
		{"record: blockfrost", func(t *testing.T, _ string, m *manifest.Manifest) {
			m.Update(func(m *manifest.Manifest) error {
				m.Source = &manifest.Source{Kind: manifest.SourceBlockfrost}
				return nil
			})
		}, folderBlockfrost},
		{"record: wallet", func(t *testing.T, _ string, m *manifest.Manifest) {
			m.Update(func(m *manifest.Manifest) error {
				m.Source = &manifest.Source{Kind: manifest.SourceWallet, Address: testutil.Stake1}
				return nil
			})
		}, folderWallet},
		{"record: policy", func(t *testing.T, _ string, m *manifest.Manifest) {
			m.Update(func(m *manifest.Manifest) error {
				m.Source = &manifest.Source{Kind: manifest.SourcePolicy, Policy: testutil.PolA}
				return nil
			})
		}, folderPolicy},
		// A folder an earlier version wrote has no record.
		{"inventory, no record", func(t *testing.T, _ string, m *manifest.Manifest) {
			m.Update(func(m *manifest.Manifest) error { m.Inventory = &manifest.Inventory{CompletedAt: now}; return nil })
		}, folderBlockfrost},
		{"a pin in another state, no record", func(t *testing.T, _ string, m *manifest.Manifest) {
			m.Update(func(m *manifest.Manifest) error { m.Add(&manifest.Pin{CID: "Qm1", State: "pinned"}); return nil })
		}, folderBlockfrost},
		{"wallet pins, no record", func(t *testing.T, _ string, m *manifest.Manifest) {
			m.Update(func(m *manifest.Manifest) error { m.Add(&manifest.Pin{CID: "Qm1", State: "wallet"}); return nil })
		}, folderTest},
		{"a scan, no record", func(t *testing.T, dir string, _ *manifest.Manifest) {
			os.WriteFile(filepath.Join(dir, scanFile), []byte("{}\n"), 0o600)
		}, folderTest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			m := openManifest(t, dir)
			c.setup(t, dir, m)
			if got := readFolder(dir, m).kind; got != c.want {
				t.Errorf("kind %d, want %d", got, c.want)
			}
		})
	}
}

func TestModeQuestionAsksAgainAndNeverEchoes(t *testing.T) {
	setHome(t)
	var out strings.Builder
	u := NewTestUI(strings.NewReader("seven\n7\n\n"), &out)
	mode, _, err := chooseMode(u, Options{})
	if err != nil || mode != modeBlockfrost {
		t.Fatalf("mode %d, %v", mode, err)
	}
	if strings.Count(out.String(), "Please type 1, 2 or 3.") != 2 {
		t.Errorf("output:\n%s", out.String())
	}
	if strings.Contains(out.String(), "seven") {
		t.Error("what was typed was repeated")
	}
	for _, in := range []string{"2\n", "3\n"} {
		want := map[string]runMode{"2\n": modeWallet, "3\n": modePolicy}[in]
		if got, _, err := chooseMode(NewTestUI(strings.NewReader(in), &out), Options{}); err != nil || got != want {
			t.Errorf("%q: %d, %v", in, got, err)
		}
	}
}

// A returning user presses Enter once: the default is the mode of the one
// default folder that holds a backup, and 1 when none or several do.
func TestModeDefaultFollowsTheDefaultFolderThatHoldsABackup(t *testing.T) {
	home := setHome(t)
	ask := func() (runMode, string) {
		var out strings.Builder
		mode, _, err := chooseMode(NewTestUI(strings.NewReader("\n"), &out), Options{})
		if err != nil {
			t.Fatal(err)
		}
		return mode, out.String()
	}
	if mode, _ := ask(); mode != modeBlockfrost {
		t.Errorf("no backup: default %d", mode)
	}
	m := openManifest(t, filepath.Join(home, "repinit-policy-backup"))
	m.Update(func(m *manifest.Manifest) error {
		m.Source = &manifest.Source{Kind: manifest.SourcePolicy, Policy: testutil.PolA}
		return nil
	})
	if mode, out := ask(); mode != modePolicy || !strings.Contains(out, "Choose 1, 2 or 3 [3]") {
		t.Errorf("one policy backup: default %d\n%s", mode, out)
	}
	m = openManifest(t, filepath.Join(home, "repinit-wallet-backup"))
	m.Update(func(m *manifest.Manifest) error {
		m.Source = &manifest.Source{Kind: manifest.SourceWallet, Address: testutil.Stake1}
		return nil
	})
	if mode, _ := ask(); mode != modeBlockfrost {
		t.Errorf("two backups: default %d", mode)
	}
}

// A folder given with -dir that holds a backup answers the question, and the
// wizard says so; a new one is asked.
func TestFolderGivenWithDirAnswersTheModeQuestion(t *testing.T) {
	setHome(t)
	for _, c := range []struct {
		src  *manifest.Source
		want runMode
		say  string
	}{
		{&manifest.Source{Kind: manifest.SourceBlockfrost}, modeBlockfrost, "a backup of Blockfrost IPFS pins"},
		{&manifest.Source{Kind: manifest.SourceWallet, Address: testutil.Stake1}, modeWallet, "a backup of a wallet's tokens"},
		{&manifest.Source{Kind: manifest.SourcePolicy, Policy: testutil.PolA}, modePolicy, "a backup of a policy's tokens"},
	} {
		dir := t.TempDir()
		openManifest(t, dir).Update(func(m *manifest.Manifest) error { m.Source = c.src; return nil })
		var out strings.Builder
		mode, _, err := chooseMode(NewTestUI(strings.NewReader(""), &out), Options{Dir: dir})
		if err != nil || mode != c.want || !strings.Contains(out.String(), c.say) || strings.Contains(out.String(), "Choose 1") {
			t.Errorf("%v: mode %d, %v\n%s", c.src.Kind, mode, err, out.String())
		}
	}
	var out strings.Builder
	mode, _, err := chooseMode(NewTestUI(strings.NewReader("3\n"), &out), Options{Dir: t.TempDir()})
	if err != nil || mode != modePolicy || !strings.Contains(out.String(), "Choose 1, 2 or 3") {
		t.Errorf("a new folder: mode %d, %v", mode, err)
	}
}

// A folder inside OneDrive or iCloud Drive gets a warning, and the user may
// choose another one.
func TestFolderInsideACloudFolderIsWarnedAbout(t *testing.T) {
	home := setHome(t)
	oneDrive := filepath.Join(home, "OneDrive")
	t.Setenv("OneDrive", oneDrive)
	for _, c := range []struct{ dir, svc string }{
		{filepath.Join(oneDrive, "Documents", "backup"), "OneDrive"},
		{filepath.Join(home, "Library", "Mobile Documents", "com~apple~CloudDocs", "x"), "iCloud Drive"},
	} {
		var out strings.Builder
		other := filepath.Join(home, "elsewhere")
		u := NewTestUI(strings.NewReader(c.dir+"\ny\n\n"), &out)
		got, err := chooseDirAt(u, "", other)
		if err != nil || got != other {
			t.Fatalf("%s: %q, %v\n%s", c.svc, got, err, out.String())
		}
		if strings.Count(out.String(), "Folder ["+other+"]") != 2 {
			t.Errorf("%s: the offered folder changed:\n%s", c.svc, out.String())
		}
		if !strings.Contains(out.String(), "This folder is inside "+c.svc) || !strings.Contains(out.String(), "Choose a different folder? [Y/n]") {
			t.Errorf("%s: output:\n%s", c.svc, out.String())
		}
	}
	// Keeping it is allowed.
	var out strings.Builder
	dir := filepath.Join(oneDrive, "b")
	got, err := chooseDirAt(NewTestUI(strings.NewReader(dir+"\nn\n"), &out), "", home)
	if err != nil || got != dir {
		t.Errorf("%q, %v", got, err)
	}
	// When the folder offered is the synced one, the same name directly in
	// the home folder is offered instead.
	out.Reset()
	got, err = chooseDirAt(NewTestUI(strings.NewReader("\ny\n\n"), &out), "", filepath.Join(oneDrive, "backup"))
	if err != nil || got != filepath.Join(home, "backup") {
		t.Errorf("%q, %v\n%s", got, err, out.String())
	}
	// A folder beside it is not inside it.
	if syncRoot(oneDrive+"-other") != "" || syncRoot(home) != "" {
		t.Error("a folder outside a sync folder was warned about")
	}
}

// The Blockfrost flow records its kind once the listing is in, and a folder
// an earlier version wrote, with no record, is still read as a Blockfrost
// folder.
func TestBlockfrostFolderIsRecorded(t *testing.T) {
	bf := twoFiles(t)
	dir := t.TempDir()
	runNew(t, Options{Dir: dir, Kubo: "none", Filebase: "none", Pinata: "none", BlockfrostURL: bf.URL}, secretID+"\n")
	m, _ := manifest.Open(dir)
	if m.Source == nil || m.Source.Kind != manifest.SourceBlockfrost {
		t.Fatalf("source %+v", m.Source)
	}
	m.Update(func(m *manifest.Manifest) error { m.Source = nil; return nil })
	out := run(t, Options{Dir: dir, Kubo: "none", Filebase: "none", Pinata: "none", BlockfrostURL: bf.URL}, "\n\n")
	if strings.Contains(out, "What do you want to back up?") || !strings.Contains(out, "already holds a backup of Blockfrost IPFS pins") {
		t.Errorf("output:\n%s", out)
	}
}

func TestNextFreeDirCountsUp(t *testing.T) {
	base := filepath.Join(t.TempDir(), "repinit-wallet-backup")
	if got := nextFreeDir(base); got != base+"-2" {
		t.Errorf("got %s", got)
	}
	openManifest(t, base+"-2").Update(func(m *manifest.Manifest) error {
		m.Source = &manifest.Source{Kind: manifest.SourceWallet, Address: testutil.Stake1}
		return nil
	})
	if got := nextFreeDir(base); got != base+"-3" {
		t.Errorf("got %s", got)
	}
	// From a name that already ends -N.
	if got := nextFreeDir(base + "-2"); got != base+"-3" {
		t.Errorf("got %s", got)
	}
	// An empty folder is free.
	os.MkdirAll(base+"-3", 0o755)
	if got := nextFreeDir(base); got != base+"-3" {
		t.Errorf("got %s", got)
	}
}
