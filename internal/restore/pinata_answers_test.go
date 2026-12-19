package restore_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/restore"
	"github.com/crypto2099/repinit/internal/testutil"
)

// answering makes the fake answer every call of kind for which pick is
// true with a.
func answering(fp *testutil.FakePinata, kind string, pick func(*http.Request) bool, a testutil.FakeAnswer) {
	fp.Mu.Lock()
	defer fp.Mu.Unlock()
	fp.Hook = func(k string, r *http.Request) *testutil.FakeAnswer {
		if k == kind && pick(r) {
			ans := a
			return &ans
		}
		return nil
	}
}

func always(*http.Request) bool { return true }

// A gateway refusal about one file is recorded against it, every other
// file is pinned, and later runs try it again without stopping.
func TestPinataFileRefusedAtTheGatewayIsRecordedAndTheRunGoesOn(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t,
		pnFile(901, 1000, testutil.KuboDefault, "pinned"),
		pnFile(902, 1000, testutil.KuboDefault, "pinned"),
		pnFile(903, 1000, testutil.KuboDefault, "pinned"),
	)
	bad := f.cids[0]
	answering(fp, "gateway", func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, bad) },
		testutil.FakeAnswer{Status: 403, Body: "This content type cannot be served from this gateway - ERR_ID:00023",
			Header: map[string]string{"Content-Type": "text/plain"}})
	for run := 1; run <= 3; run++ {
		res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
		if res.Stopped != nil || res.Failed != 1 || res.Pinned+res.StillPinned != 2 {
			t.Fatalf("run %d: %+v", run, res)
		}
		r := f.restore(bad, manifest.KindPinata)
		if r.Status != manifest.RestoreFailed || !strings.Contains(r.Error, "could not be checked") ||
			!strings.Contains(r.Error, "ERR_ID:00023") {
			t.Fatalf("run %d: recorded %+v", run, r)
		}
	}
	if n := fp.CallCount("upload"); n != 3 {
		t.Fatalf("%d uploads; each file goes up once", n)
	}
}

// An upload refused for one file is recorded against it, and the run
// goes on to the next.
func TestPinataUploadRefusedForOneFileIsRecordedAndTheRunGoesOn(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnFile(911, 1000, testutil.KuboDefault, "pinned"), pnFile(912, 3000, testutil.KuboDefault, "pinned"))
	answering(fp, "upload", func(r *http.Request) bool { return r.ContentLength < 2000 },
		testutil.FakeAnswer{Status: 403, Body: `{"error":{"reason":"FORBIDDEN","details":"This file type is not allowed"}}`})
	for run := 1; run <= 2; run++ {
		res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
		if res.Stopped != nil || res.Failed != 1 || res.Pinned+res.StillPinned != 1 {
			t.Fatalf("run %d: %+v", run, res)
		}
	}
	r := f.restore(f.cids[0], manifest.KindPinata)
	if !strings.Contains(r.Error, "Pinata did not accept the upload: it answered HTTP 403") ||
		!strings.Contains(r.Error, "This file type is not allowed") {
		t.Fatalf("recorded %+v", r)
	}
	if r := f.restore(f.cids[1], manifest.KindPinata); r.Status != manifest.RestoreOK {
		t.Fatalf("second file %+v", r)
	}
}

// Answers that may each be about one file stop the run at the third in a
// row, which is still recorded, with a note that shows Pinata's answer
// and names the likely causes.
func TestPinataUploadRefusalsInARowStopTheRun(t *testing.T) {
	cases := []struct {
		name   string
		answer testutil.FakeAnswer
		shows  string
	}{
		{"refused", testutil.FakeAnswer{Status: 403, Body: `{"error":{"reason":"FORBIDDEN","details":"Account is over its limit"}}`}, "Account is over its limit"},
		{"server error", testutil.FakeAnswer{Status: 500, Body: `{"error":"internal"}`}, "HTTP 500"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fp := testutil.NewFakePinata(t, pnJWT)
			f := pnFolder(t, pnFile(921, 1000, testutil.KuboDefault, "pinned"), pnFile(922, 1000, testutil.KuboDefault, "pinned"),
				pnFile(923, 1000, testutil.KuboDefault, "pinned"), pnFile(924, 1000, testutil.KuboDefault, "pinned"))
			answering(fp, "upload", always, tc.answer)
			res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
			var last *restore.StopAfterError
			if !errors.As(res.Stopped, &last) || res.Failed != 3 || res.Remaining != 1 {
				t.Fatalf("result %+v", res)
			}
			for _, want := range []string{"refused or failed 3 uploads in a row", tc.shows, "Files write permission", "plan's limit", "tries the other files first"} {
				if !strings.Contains(last.Note, want) {
					t.Errorf("note lacks %q:\n%s", want, last.Note)
				}
			}
			noPnSecret(t, "the note", last.Note)
			if r := f.restore(f.cids[2], manifest.KindPinata); r == nil || r.Status != manifest.RestoreFailed {
				t.Fatalf("the third refusal was not recorded: %+v", r)
			}
			if r := f.restore(f.cids[3], manifest.KindPinata); r != nil {
				t.Fatalf("recorded after the stop: %+v", r)
			}
		})
	}
}

// A gateway that fails every read is asked again before each file counts
// as failed, and three such files in a row stop the run.
func TestPinataGatewayOutageIsRetriedAndStopsTheRun(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnFile(951, 1000, testutil.KuboDefault, "pinned"), pnFile(952, 1000, testutil.KuboDefault, "pinned"),
		pnFile(953, 1000, testutil.KuboDefault, "pinned"), pnFile(954, 1000, testutil.KuboDefault, "pinned"))
	answering(fp, "gateway", always, testutil.FakeAnswer{Status: 500, Body: "Internal Server Error", Header: map[string]string{"Content-Type": "text/plain"}})
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	var last *restore.StopAfterError
	if !errors.As(res.Stopped, &last) || res.Failed != 3 || res.Remaining != 1 {
		t.Fatalf("result %+v", res)
	}
	if n := fp.CallCount("gateway"); n < 3*3 {
		t.Fatalf("the gateway was asked %d times for 3 files; a server error is retried", n)
	}
	if !strings.Contains(last.Note, "server error for 3 files in a row") || !strings.Contains(last.Note, "HTTP 500") ||
		!strings.Contains(last.Note, "tries the other files first") {
		t.Fatalf("note:\n%s", last.Note)
	}
}

// A file checked in full ends a run of answer failures.
func TestPinataCheckedFileResetsTheCount(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnFile(961, 1000, testutil.KuboDefault, "pinned"), pnFile(962, 1000, testutil.KuboDefault, "pinned"),
		pnFile(963, 1000, testutil.KuboDefault, "pinned"), pnFile(964, 1000, testutil.KuboDefault, "pinned"),
		pnFile(965, 1000, testutil.KuboDefault, "pinned"))
	good := f.cids[2]
	answering(fp, "gateway", func(r *http.Request) bool { return !strings.HasSuffix(r.URL.Path, good) },
		testutil.FakeAnswer{Status: 401, Body: "Unauthorized", Header: map[string]string{"Content-Type": "text/plain"}})
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Stopped != nil || res.Failed != 4 || res.Pinned != 1 {
		t.Fatalf("result %+v", res)
	}
}

// Backups that cannot be read while they are sent fail with a local
// cause, which is not an answer from Pinata and does not count toward
// stopping the run.
func TestPinataLocalFailuresWhileSendingDoNotCount(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnFile(1011, 4_000_000, testutil.KuboDefault, "pinned"), pnFile(1012, 4_000_000, testutil.KuboDefault, "pinned"),
		pnFile(1013, 4_000_000, testutil.KuboDefault, "pinned"), pnFile(1014, 1000, testutil.KuboDefault, "pinned"))
	var cars []string
	for _, c := range f.cids[:3] {
		cars = append(cars, f.car(c))
	}
	fp.Mu.Lock()
	n := 0
	fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
		if kind == "upload" && r.ContentLength > 1_000_000 && n < len(cars) {
			// Each large backup is cut short once its upload has begun;
			// they are sent in order, one at a time.
			os.Truncate(cars[n], 2000)
			n++
		}
		return nil
	}
	fp.Mu.Unlock()
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Stopped != nil || res.Failed != 3 || res.Pinned != 1 {
		t.Fatalf("result %+v", res)
	}
}

// Failures with a local cause, here damaged backups, are not answers from
// Pinata and do not count toward stopping the run.
func TestPinataLocalFailuresDoNotCount(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnFile(966, 1000, testutil.KuboDefault, "pinned"), pnFile(967, 1000, testutil.KuboDefault, "pinned"),
		pnFile(968, 1000, testutil.KuboDefault, "pinned"), pnFile(969, 1000, testutil.KuboDefault, "pinned"))
	for _, c := range f.cids[:3] {
		os.WriteFile(f.car(c), []byte("damaged"), 0o644)
	}
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Stopped != nil || res.Failed != 3 || res.Pinned != 1 {
		t.Fatalf("result %+v", res)
	}
}

// A file whose backup cannot be read while it is sent is a bad backup,
// not a connection that failed.
func TestPinataBackupThatFailsWhileSendingIsABadBackup(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnFile(970, 8_000_000, testutil.KuboDefault, "pinned"))
	car := f.car(f.cids[0])
	fp.Mu.Lock()
	fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
		if kind == "upload" {
			// The request has arrived; most of the body has not been read
			// out of the backup yet.
			os.Truncate(car, 2000)
		}
		return nil
	}
	fp.Mu.Unlock()
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Stopped != nil || res.Failed != 1 {
		t.Fatalf("result %+v", res)
	}
	var p *manifest.Pin
	f.m.View(func(m *manifest.Manifest) { p = m.Get(f.cids[0]) })
	r := p.Restores[manifest.KindPinata]
	if strings.Contains(r.Error, "cannot connect") || !strings.Contains(r.Error, "backup file failed its check") {
		t.Fatalf("recorded %+v", r)
	}
	if p.Backup.Status != manifest.BackupFailed {
		t.Fatalf("the backup is still recorded as good: %+v", p.Backup)
	}
}

// An upload Pinata answers with another CID is recorded as failed and the
// run goes on; files that need the same profile are not sent for the rest
// of the run, and files of other profiles still are.
func TestPinataWrongCIDStopsItsProfileForTheRestOfTheRun(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t,
		pnFile(981, 500_000, v2025, "pinned"),
		pnFile(982, 1000, testutil.KuboDefault, "pinned"),
		pnFile(983, 400_000, v2025, "pinned"),
	)
	other := testutil.ImportFile(t, testutil.NewMemDAG(), testutil.RandomBytes(981, 500_000), testutil.KuboCIDv1).String()
	n := 0
	fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
		if kind == "upload" && r.ContentLength > 100_000 {
			// What Pinata would answer if its 2025 profile differed from
			// the local one: a new file under another CID.
			n++
			id := fmt.Sprintf("01a25d11-eeee-7000-8000-%012d", n)
			fp.Files = append(fp.Files, testutil.PinataFile{ID: id, CID: other, Name: other, Size: 500_100})
			return &testutil.FakeAnswer{Status: 200, Body: `{"data":{"id":"` + id + `","cid":"` + other + `","size":500100}}`}
		}
		return nil
	}
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Stopped != nil || res.Failed != 1 || res.Pinned != 1 || res.NotSent != 1 {
		t.Fatalf("result %+v", res)
	}
	if r := f.restore(f.cids[0], manifest.KindPinata); !strings.Contains(r.Error, "instead of the original CID") ||
		!strings.Contains(r.Error, "removing by hand") {
		t.Fatalf("first %+v", r)
	}
	if r := f.restore(f.cids[1], manifest.KindPinata); r.Status != manifest.RestoreOK {
		t.Fatalf("the v0 file after it was not pinned: %+v", r)
	}
	r := f.restore(f.cids[2], manifest.KindPinata)
	if r.Status != manifest.RestoreNotSent || r.Reason != manifest.NotSentProfileStopped ||
		!strings.Contains(r.Error, "unixfs-v1-2025 setting, which gave another file in this run") {
		t.Fatalf("third %+v", r)
	}
	if n != 1 {
		t.Fatalf("%d uploads with the stopped profile", n)
	}
	// The next run sends the file held back first, since it was never
	// tried, and the failed one after.
	res, _ = pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Stopped != nil || res.StillPinned != 1 || res.Failed != 1 || res.NotSent != 1 {
		t.Fatalf("second run %+v", res)
	}
	if r := f.restore(f.cids[2], manifest.KindPinata); r.Status != manifest.RestoreFailed {
		t.Fatalf("the file held back was not sent on the next run: %+v", r)
	}
}

// A wrong CID answered as a duplicate means the account holds those bytes
// under another CID: nothing is deleted, and the profile is still used.
func TestPinataWrongCIDAnsweredAsADuplicateDeletesNothing(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnFile(984, 1000, testutil.KuboDefault, "pinned"), pnFile(985, 1000, testutil.KuboDefault, "pinned"))
	otherData := []byte("bytes the account held under another CID")
	other := fp.Add(otherData, testutil.KuboCIDv1)
	fp.Mu.Lock()
	heldID := fp.Files[0].ID
	first := true
	fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
		if kind == "upload" && first {
			first = false
			return &testutil.FakeAnswer{Status: 200, Body: `{"data":{"id":"` + heldID + `","cid":"` + other + `","name":"` + other +
				`","size":80,"created_at":"` + time.Now().UTC().Format(time.RFC3339Nano) + `","is_duplicate":true}}`}
		}
		return nil
	}
	fp.Mu.Unlock()
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Stopped != nil || res.Failed != 1 || res.Pinned != 1 || res.NotSent != 0 {
		t.Fatalf("result %+v", res)
	}
	r := f.restore(f.cids[0], manifest.KindPinata)
	if !strings.Contains(r.Error, "already holds these bytes") || !strings.Contains(r.Error, "Nothing was deleted") {
		t.Fatalf("recorded %+v", r)
	}
	if fp.CallCount("delete") != 0 || fp.Holds(other) != 1 {
		t.Fatal("the account's file was touched")
	}
}

// An upload whose answer was lost at a proxy, though the file was made,
// keeps its room: the retry's duplicate answer names an id the walk did not
// list, which takes room, so a free account is not taken past 500 files.
func TestPinataRoomKeptAfterAnAnswerLostAtAProxy(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	fill(fp, restore.PinataFreeFiles-1, 10)
	data0 := testutil.RandomBytes(921, 1000)
	f := pnFolder(t, pnItem{data: data0, p: testutil.KuboDefault, state: "pinned"}, pnFile(922, 1000, testutil.KuboDefault, "pinned"))
	first := true
	fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
		if kind == "upload" && first {
			first = false
			fp.Files = append(fp.Files, testutil.PinataFile{ID: "01a25d11-0000-7000-8000-00000000abcd", CID: f.cids[0], Name: f.cids[0],
				Size: 1011, Data: data0, Created: time.Now()})
			return &testutil.FakeAnswer{Status: 504, Body: "gateway timeout", Header: map[string]string{"Content-Type": "text/html"}}
		}
		return nil
	}
	d := pnDest(fp, pnJWT)
	d.Free = true
	res, _ := pnRun(t, f, d, 1)
	if n := nFiles(fp); n > restore.PinataFreeFiles {
		t.Fatalf("the free account now holds %d files, past %d", n, restore.PinataFreeFiles)
	}
	if res.Pinned != 1 || res.NotSent != 1 {
		t.Fatalf("result %+v", res)
	}
}

// An upload that never got a usable answer keeps its reservation, since
// the file may exist.
func TestPinataRoomKeptWhenNoAnswerCame(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	fill(fp, restore.PinataFreeFiles-1, 10)
	f := pnFolder(t, pnFile(925, 1000, testutil.KuboDefault, "pinned"), pnFile(926, 1000, testutil.KuboDefault, "pinned"))
	answering(fp, "upload", always, testutil.FakeAnswer{Status: 500, Body: "internal"})
	d := pnDest(fp, pnJWT)
	d.Free = true
	ctx := context.Background()
	c0, _ := cid.Decode(f.cids[0])
	c1, _ := cid.Decode(f.cids[1])
	if err := d.Put(ctx, c0, f.car(f.cids[0])); err == nil {
		t.Fatal("Put succeeded")
	}
	if files, reserved := restore.AccountCount(d); files != restore.PinataFreeFiles-1 || reserved != 1 {
		t.Fatalf("files %d, reserved %d", files, reserved)
	}
	if err := d.Put(ctx, c1, f.car(f.cids[1])); !errors.Is(err, restore.ErrNotSent) {
		t.Fatalf("Put: %v", err)
	}
}

// Room is counted by file id: an id the walk listed takes none, an id this
// run counted already takes none again, and a new id takes one.
func TestPinataRoomIsCountedByFileID(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	fill(fp, 3, 10)
	f := pnFolder(t, pnFile(927, 1000, testutil.KuboDefault, "pinned"), pnFile(928, 1000, testutil.KuboDefault, "pinned"),
		pnFile(929, 1000, testutil.KuboDefault, "pinned"))
	d := pnDest(fp, pnJWT)
	d.Free = true
	ctx := context.Background()
	put := func(i int, id string, dup bool) {
		t.Helper()
		fp.Mu.Lock()
		fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
			if kind == "upload" {
				return &testutil.FakeAnswer{Status: 200, Body: fmt.Sprintf(`{"data":{"id":%q,"cid":%q,"size":1011,"is_duplicate":%v}}`, id, f.cids[i], dup)}
			}
			return nil
		}
		fp.Mu.Unlock()
		c, _ := cid.Decode(f.cids[i])
		if err := d.Put(ctx, c, f.car(f.cids[i])); err != nil {
			t.Fatal(err)
		}
	}
	put(0, "0000aaaa-00000001", true) // listed by the walk
	if files, reserved := restore.AccountCount(d); files != 3 || reserved != 0 {
		t.Fatalf("after a listed id: files %d, reserved %d", files, reserved)
	}
	put(1, "01a25d11-0000-7000-8000-000000000777", true) // new, though called a duplicate
	if files, _ := restore.AccountCount(d); files != 4 {
		t.Fatalf("after a new id: files %d", files)
	}
	put(2, "01a25d11-0000-7000-8000-000000000777", false) // counted already
	if files, reserved := restore.AccountCount(d); files != 4 || reserved != 0 {
		t.Fatalf("after the same id again: files %d, reserved %d", files, reserved)
	}
}

// The delete is tied to this upload by the answer itself: the name it
// sent and a creation time no earlier than shortly before it began. A
// file the walk did not list, such as a private one, is never deleted
// on an answer that lacks that evidence.
func TestPinataDeleteNeedsTheAnswerToNameThisUpload(t *testing.T) {
	now := func() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }
	cases := []struct {
		name, nameField, created string
		why                      string // "" means the delete goes ahead
	}{
		{"no name or time", "", "", "gives no file name"},
		{"another name", "the user's own file.png", now(), "not the name this upload sent"},
		{"no time", "SENT", "", "no creation time that could be read"},
		{"time unreadable", "SENT", "yesterday", "no creation time that could be read"},
		{"made long before", "SENT", "2026-12-01T10:00:00.000Z", "made before this upload began"},
		{"this upload", "SENT", "NOW", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fp := testutil.NewFakePinata(t, pnJWT)
			f := pnFolder(t, pnFile(931, 1000, testutil.KuboDefault, "pinned"))
			userData := []byte("the user's own file, uploaded long ago")
			userCID := fp.Add(userData, testutil.KuboCIDv1)
			fp.Mu.Lock()
			userID := fp.Files[0].ID
			// Not in the public list the walk reads.
			fp.Unlisted[userCID] = true
			fields := ""
			name := strings.ReplaceAll(tc.nameField, "SENT", f.cids[0])
			if name != "" {
				fields += fmt.Sprintf(`,"name":%q`, name)
			}
			created := strings.ReplaceAll(tc.created, "NOW", now())
			if created != "" {
				fields += fmt.Sprintf(`,"created_at":%q`, created)
			}
			fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
				if kind == "upload" {
					return &testutil.FakeAnswer{Status: 200, Body: `{"data":{"id":"` + userID + `","cid":"` + userCID + `","size":40` + fields + `}}`}
				}
				return nil
			}
			fp.Mu.Unlock()
			d := pnDest(fp, pnJWT)
			c, _ := cid.Decode(f.cids[0])
			err := d.Put(context.Background(), c, f.car(f.cids[0]))
			if !errors.Is(err, restore.ErrWrongCID) {
				t.Fatalf("Put: %v", err)
			}
			if tc.why == "" {
				if fp.CallCount("delete") != 1 {
					t.Fatalf("not deleted: %v", err)
				}
				return
			}
			if fp.CallCount("delete") != 0 || !strings.Contains(err.Error(), tc.why) || !strings.Contains(err.Error(), "removing by hand") {
				t.Fatalf("Put: %v; %d deletes", err, fp.CallCount("delete"))
			}
		})
	}
}

// Bytes read back that run past the file's length are a mismatch at once.
func TestPinataReadBackLongerThanTheFileFails(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	data := testutil.RandomBytes(940, 300_000)
	f := pnFolder(t, pnItem{data: data, p: testutil.KuboDefault, state: "pinned"})
	fp.Mu.Lock()
	fp.Serve[f.cids[0]] = append(append([]byte(nil), data...), make([]byte, 5_000_000)...)
	fp.Mu.Unlock()
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	r := f.restore(f.cids[0], manifest.KindPinata)
	if res.Failed != 1 || !strings.Contains(r.Error, "sent more than the 300000 bytes this file has") {
		t.Fatalf("result %+v, recorded %+v", res, r)
	}
}

// A gateway 403 is waited out only when it says the account does not hold
// the CID (ERR_ID:00006); any other 403 is an answer about the file.
func TestPinataGateway403SettlesOnlyForNotInAccount(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnFile(941, 1000, testutil.KuboDefault, "pinned"), pnFile(942, 1000, testutil.KuboDefault, "pinned"))
	refused, late := f.cids[0], f.cids[1]
	var refusedCalls int
	fp.Mu.Lock()
	fp.NotServed[late] = 2
	fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
		if kind == "gateway" && strings.HasSuffix(r.URL.Path, refused) {
			refusedCalls++
			return &testutil.FakeAnswer{Status: 403, Body: "Forbidden - ERR_ID:00023", Header: map[string]string{"Content-Type": "text/plain"}}
		}
		return nil
	}
	fp.Mu.Unlock()
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Failed != 1 || res.Pinned != 1 {
		t.Fatalf("result %+v", res)
	}
	fp.Mu.Lock()
	defer fp.Mu.Unlock()
	if refusedCalls != 1 {
		t.Fatalf("a 403 without ERR_ID:00006 was asked %d times", refusedCalls)
	}
}

// A CIDv1 written for a DAG that `ipfs add` made as CIDv0 goes up with
// the v0 profile and checks.
func TestPinataCIDv1TextOfAV0DAGGoesUpWithV0(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	data := testutil.RandomBytes(971, 600_000)
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, data, testutil.KuboDefault)
	c1 := cid.NewCidV1(cid.DagProtobuf, root.Hash())
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, manifest.CARDir), 0o755)
	m, err := manifest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	rel := manifest.CARPath(c1.String())
	if err := os.WriteFile(m.AbsPath(rel), testutil.CAR(t, d, c1), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := carfile.VerifyFile(m.AbsPath(rel), c1)
	if err != nil {
		t.Fatal(err)
	}
	m.Update(func(m *manifest.Manifest) error {
		m.Add(&manifest.Pin{CID: c1.String(), State: "pinned", Backup: &manifest.Backup{Status: manifest.BackupOK, CAR: rel, Blocks: st.Blocks, Bytes: st.Bytes}})
		return nil
	})
	f := &folder{m: m, cids: []string{c1.String()}}
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Pinned != 1 {
		t.Fatalf("result %+v, recorded %+v", res, f.restore(c1.String(), manifest.KindPinata))
	}
	fp.Mu.Lock()
	defer fp.Mu.Unlock()
	if len(fp.Uploads) != 1 || fp.Uploads[0].CIDVersion != "v0" || fp.Uploads[0].CID != root.String() {
		t.Fatalf("uploads %+v", fp.Uploads)
	}
}

// A pin lost at Pinata is noticed by the confirm pass, from a complete
// walk, and pinned again.
func TestPinataLostPinIsNoticedByTheConfirmPass(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnFile(991, 1000, testutil.KuboDefault, "pinned"), pnFile(992, 1000, testutil.KuboDefault, "pinned"))
	pnRun(t, f, pnDest(fp, pnJWT), 1)
	fp.Mu.Lock()
	fp.Files = fp.Files[1:]
	fp.Mu.Unlock()
	d := pnDest(fp, pnJWT)
	if _, err := d.Walk(context.Background()); err != nil {
		t.Fatal(err)
	}
	res, _ := pnRun(t, f, d, 1)
	if res.Lost != 1 || res.Pinned != 1 || res.StillPinned != 1 {
		t.Fatalf("result %+v", res)
	}
}

// A page of the file list that lists a file an earlier page listed leaves
// the walk incomplete.
func TestPinataWalkStopsOnARepeatedFile(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	answering(fp, "list", always, testutil.FakeAnswer{Status: 200,
		Body: `{"data":{"files":[{"id":"0000aaaa-00000001","cid":"QmZuzqnEtY8tZbqLAvJRP5QdxAkJ9QypmdqshG7YLMz9df","size":80}],"next_page_token":"TOKEN"}}`})
	fp.Mu.Lock()
	page := 0
	hook := fp.Hook
	fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
		a := hook(kind, r)
		if a != nil {
			page++
			a.Body = strings.Replace(a.Body, "TOKEN", fmt.Sprintf("token-%d", page), 1)
		}
		return a
	}
	fp.Mu.Unlock()
	acct, err := pnDest(fp, pnJWT).Walk(context.Background())
	if err != nil || acct.Complete || !strings.Contains(acct.Why, "listed a file already listed") || page != 2 {
		t.Fatalf("walk %+v, %v, %d pages", acct, err, page)
	}
}

// Each answer that may be about one file is recorded against that file,
// in plain words with Pinata's answer, and the run goes on.
func TestPinataAnswersAboutOneFileAreRecordedPerFile(t *testing.T) {
	text := map[string]string{"Content-Type": "text/plain"}
	cases := []struct {
		name, kind string
		answer     testutil.FakeAnswer
		want       string
	}{
		{"upload bad request", "upload", testutil.FakeAnswer{Status: 400, Body: `{"error":"bad file"}`}, "Pinata did not accept the upload: it answered HTTP 400, bad file"},
		{"upload plan refuses", "upload", testutil.FakeAnswer{Status: 403, Body: `{"error":{"reason":"FORBIDDEN","details":"This feature is not supported by the current plan type"}}`}, "HTTP 403, FORBIDDEN"},
		{"upload payment", "upload", testutil.FakeAnswer{Status: 402, Body: `{"error":"payment required"}`}, "HTTP 402, payment required"},
		{"upload too large", "upload", testutil.FakeAnswer{Status: 413, Body: `{"error":"too large"}`}, "HTTP 413, too large"},
		{"upload server error", "upload", testutil.FakeAnswer{Status: 500, Body: `{"error":"internal"}`}, "HTTP 500, internal"},
		{"upload bad gateway", "upload", testutil.FakeAnswer{Status: 502, Body: `<html>bad gateway</html>`}, "HTTP 502"},
		{"upload unavailable", "upload", testutil.FakeAnswer{Status: 503, Body: `{"error":"unavailable"}`}, "HTTP 503, unavailable"},
		{"upload timeout", "upload", testutil.FakeAnswer{Status: 504, Body: `gateway timeout`}, "a server error, the last of the 3 times it was sent"},
		{"gateway 401", "gateway", testutil.FakeAnswer{Status: 401, Body: "Unauthorized", Header: text}, "It was uploaded, but it could not be checked"},
		{"gateway 404", "gateway", testutil.FakeAnswer{Status: 404, Body: "Not Found", Header: text}, "HTTP 404"},
		{"gateway 00006", "gateway", testutil.FakeAnswer{Status: 403, Body: testutil.NotPinnedText, Header: text}, "ERR_ID:00006"},
		{"gateway 500", "gateway", testutil.FakeAnswer{Status: 500, Body: "Internal Server Error", Header: text}, "HTTP 500"},
		{"gateway 504", "gateway", testutil.FakeAnswer{Status: 504, Body: "Gateway Timeout", Header: text}, "HTTP 504"},
		{"gateway redirect", "gateway", testutil.FakeAnswer{Status: 302, Header: map[string]string{"Location": "https://example.com/"}}, "redirect"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fp := testutil.NewFakePinata(t, pnJWT)
			// The file answered about is the larger one, which its upload's
			// length tells apart.
			f := pnFolder(t, pnFile(1001, 3000, testutil.KuboDefault, "pinned"), pnFile(1002, 1000, testutil.KuboDefault, "pinned"))
			bad := f.cids[0]
			answering(fp, tc.kind, func(r *http.Request) bool {
				if tc.kind == "upload" {
					return r.ContentLength > 2500
				}
				return strings.HasSuffix(r.URL.Path, bad)
			}, tc.answer)
			res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
			if res.Stopped != nil || res.Failed != 1 || res.Pinned != 1 {
				t.Fatalf("result %+v", res)
			}
			r := f.restore(bad, manifest.KindPinata)
			if r.Status != manifest.RestoreFailed || !strings.Contains(r.Error, tc.want) {
				t.Fatalf("recorded %+v", r)
			}
			noPnSecret(t, "the record", r.Error)
		})
	}
}
