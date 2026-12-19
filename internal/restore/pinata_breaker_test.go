package restore_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/restore"
	"github.com/crypto2099/repinit/internal/testutil"
)

var textPlain = map[string]string{"Content-Type": "text/plain"}

// refusingAtGateway makes the fake's gateway answer every read of one of
// the CIDs in bad with a.
func refusingAtGateway(fp *testutil.FakePinata, bad []string, a testutil.FakeAnswer) {
	answering(fp, "gateway", func(r *http.Request) bool {
		for _, c := range bad {
			if strings.HasSuffix(r.URL.Path, c) {
				return true
			}
		}
		return false
	}, a)
}

// htmlFile is a small HTML page, different for each seed.
func htmlFile(seed int) pnItem {
	page := fmt.Sprintf("<!DOCTYPE html>\n<html><head><title>Token %d</title></head><body><p>Token %d</p></body></html>\n", seed, seed)
	return pnItem{data: []byte(page), p: testutil.KuboDefault, state: "pinned"}
}

// A file Pinata's upload host keeps failing with a server error is sent
// three times, recorded as failed, and the files after it are pinned. On
// the next run it goes last and is sent three times again.
func TestPinataUploadServerErrorForOneFileIsRecordedAfterThreeSends(t *testing.T) {
	for _, status := range []int{502, 503, 504} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			fp := testutil.NewFakePinata(t, pnJWT)
			f := pnFolder(t,
				pnFile(1001, 40_000, testutil.KuboDefault, "pinned"),
				pnFile(1002, 1000, testutil.KuboDefault, "pinned"),
				pnFile(1003, 1000, testutil.KuboDefault, "pinned"),
			)
			sends := 0
			fp.Mu.Lock()
			fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
				if kind == "upload" && r.ContentLength > 20_000 {
					sends++
					// A proxy in front of the upload host failing on this file.
					return &testutil.FakeAnswer{Status: status, Body: "<html>server error</html>", Header: map[string]string{"Content-Type": "text/html"}}
				}
				return nil
			}
			fp.Mu.Unlock()
			res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
			if res.Stopped != nil || res.Failed != 1 || res.Pinned != 2 {
				t.Fatalf("result %+v", res)
			}
			r := f.restore(f.cids[0], manifest.KindPinata)
			if r == nil || r.Status != manifest.RestoreFailed || !strings.Contains(r.Error, fmt.Sprintf("HTTP %d", status)) ||
				!strings.Contains(r.Error, "server error") {
				t.Fatalf("recorded %+v", r)
			}
			fp.Mu.Lock()
			n := sends
			fp.Mu.Unlock()
			if n != 3 {
				t.Fatalf("the file was sent %d times", n)
			}
			res, _ = pnRun(t, f, pnDest(fp, pnJWT), 1)
			fp.Mu.Lock()
			n = sends
			fp.Mu.Unlock()
			if res.Stopped != nil || res.StillPinned != 2 || res.Failed != 1 || n != 6 {
				t.Fatalf("second run %+v, %d sends", res, n)
			}
		})
	}
}

// When the upload host fails every file, three files in a row stop the
// run, each sent three times.
func TestPinataUploadOutageStopsTheRunAfterThreeFiles(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnFile(1011, 1000, testutil.KuboDefault, "pinned"), pnFile(1012, 1000, testutil.KuboDefault, "pinned"),
		pnFile(1013, 1000, testutil.KuboDefault, "pinned"), pnFile(1014, 1000, testutil.KuboDefault, "pinned"))
	answering(fp, "upload", always, testutil.FakeAnswer{Status: 503, Body: `{"error":"unavailable"}`})
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	var last *restore.StopAfterError
	if !errors.As(res.Stopped, &last) || res.Failed != 3 || res.Remaining != 1 {
		t.Fatalf("result %+v", res)
	}
	if n := fp.CallCount("upload"); n != 9 {
		t.Fatalf("%d uploads for three files", n)
	}
	if !strings.Contains(last.Note, "HTTP 503") || !strings.Contains(last.Note, "upload service is having trouble") {
		t.Fatalf("note:\n%s", last.Note)
	}
}

// Once a file has been read back and checked, the gateway is known to
// serve the account's files, so later refusals are about their own files:
// each is recorded and none counts toward stopping the run.
func TestPinataRefusalsAfterACheckedFileAreAboutTheirFiles(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnFile(1021, 1000, testutil.KuboDefault, "pinned"),
		pnFile(1022, 1000, testutil.KuboDefault, "pinned"), pnFile(1023, 1000, testutil.KuboDefault, "pinned"),
		pnFile(1024, 1000, testutil.KuboDefault, "pinned"), pnFile(1025, 1000, testutil.KuboDefault, "pinned"))
	refusingAtGateway(fp, f.cids[1:], testutil.FakeAnswer{Status: 401, Body: "Unauthorized", Header: textPlain})
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Stopped != nil || res.Pinned != 1 || res.Failed != 4 {
		t.Fatalf("result %+v", res)
	}
}

// A gateway that fails with server errors is an outage, which counts
// toward stopping the run even after a file was checked.
func TestPinataGatewayOutageCountsAfterACheckedFile(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnFile(1031, 1000, testutil.KuboDefault, "pinned"),
		pnFile(1032, 1000, testutil.KuboDefault, "pinned"), pnFile(1033, 1000, testutil.KuboDefault, "pinned"),
		pnFile(1034, 1000, testutil.KuboDefault, "pinned"), pnFile(1035, 1000, testutil.KuboDefault, "pinned"))
	refusingAtGateway(fp, f.cids[1:], testutil.FakeAnswer{Status: 500, Body: "Internal Server Error", Header: textPlain})
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	var last *restore.StopAfterError
	if !errors.As(res.Stopped, &last) || res.Pinned != 1 || res.Failed != 3 || res.Remaining != 1 {
		t.Fatalf("result %+v", res)
	}
}

// A read-back refused for a file whose bytes are HTML never counts toward
// stopping the run, and its record says why it could not be checked.
func TestPinataHTMLFilesTheGatewayRefusesNeverStopTheRun(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, htmlFile(1), htmlFile(2), htmlFile(3), htmlFile(4), pnFile(1041, 1000, testutil.KuboDefault, "pinned"))
	refusingAtGateway(fp, f.cids[:4], testutil.FakeAnswer{Status: 403, Body: "Forbidden", Header: textPlain})
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Stopped != nil || res.Failed != 4 || res.Pinned != 1 {
		t.Fatalf("result %+v", res)
	}
	r := f.restore(f.cids[0], manifest.KindPinata)
	for _, want := range []string{"It is in your Pinata account", "this file is HTML", "refuses to serve HTML from a mypinata.cloud address", "asks for a custom domain", "not counted as pinned", "HTTP 403"} {
		if !strings.Contains(r.Error, want) {
			t.Fatalf("record lacks %q: %+v", want, r)
		}
	}
	noPnSecret(t, "the record", r.Error)
}

// The same refusals for files that are not HTML, met before anything was
// checked, stop the run at the third.
func TestPinataRefusalsBeforeAnythingIsCheckedStopTheRun(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnFile(1051, 1000, testutil.KuboDefault, "pinned"), pnFile(1052, 1000, testutil.KuboDefault, "pinned"),
		pnFile(1053, 1000, testutil.KuboDefault, "pinned"), pnFile(1054, 1000, testutil.KuboDefault, "pinned"))
	refusingAtGateway(fp, f.cids[:3], testutil.FakeAnswer{Status: 403, Body: "Forbidden", Header: textPlain})
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	var last *restore.StopAfterError
	if !errors.As(res.Stopped, &last) || res.Failed != 3 || res.Remaining != 1 {
		t.Fatalf("result %+v", res)
	}
}

// Files the gateway refuses that come together in the pin list stop a
// run at the third while nothing has been checked yet, but each run puts
// the refused ones last, so the good file behind them is pinned within
// three runs. Each stop names both likely causes and says the next run
// tries the other files first.
func TestPinataClusterOfRefusedFilesDoesNotHoldBackTheRest(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	var items []pnItem
	for i := range 7 {
		items = append(items, pnFile(int64(1100+i), 1000+i, testutil.KuboDefault, "pinned"))
	}
	items = append(items, pnFile(1200, 5000, testutil.KuboDefault, "pinned"))
	f := pnFolder(t, items...)
	refusingAtGateway(fp, f.cids[:7], testutil.FakeAnswer{Status: 403, Body: "Forbidden", Header: textPlain})
	good := f.cids[7]
	for run := 1; ; run++ {
		res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
		var last *restore.StopAfterError
		if errors.As(res.Stopped, &last) {
			for _, want := range []string{"access controls", "of a kind the gateway does not serve", "HTTP 403", "tries the other files first"} {
				if !strings.Contains(strings.ReplaceAll(last.Note, "\n", " "), want) {
					t.Fatalf("run %d: note lacks %q:\n%s", run, want, last.Note)
				}
			}
		}
		if r := f.restore(good, manifest.KindPinata); r != nil && r.Status == manifest.RestoreOK {
			if run > 3 {
				t.Fatalf("the good file was pinned only in run %d", run)
			}
			return
		}
		if run == 3 {
			t.Fatal("the good file was not pinned in three runs")
		}
	}
}

// A wrong CID neither counts toward stopping the run nor ends a run of
// refusals: two refusals, a wrong CID and a third refusal stop the run at
// the third refusal.
func TestPinataWrongCIDNeitherCountsNorResetsTheCount(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t,
		pnFile(1061, 1000, testutil.KuboDefault, "pinned"),
		pnFile(1062, 1000, testutil.KuboDefault, "pinned"),
		pnFile(1063, 500_000, v2025, "pinned"),
		pnFile(1064, 1000, testutil.KuboDefault, "pinned"),
		pnFile(1065, 1000, testutil.KuboDefault, "pinned"),
	)
	other := testutil.ImportFile(t, testutil.NewMemDAG(), testutil.RandomBytes(1063, 500_000), testutil.KuboCIDv1).String()
	fp.Mu.Lock()
	fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
		if kind != "upload" {
			return nil
		}
		if r.ContentLength > 100_000 {
			// The 2025 profile giving another CID than the local one.
			id := "01a25d11-eeee-7000-8000-000000000001"
			fp.Files = append(fp.Files, testutil.PinataFile{ID: id, CID: other, Name: other, Size: 500_100})
			return &testutil.FakeAnswer{Status: 200, Body: `{"data":{"id":"` + id + `","cid":"` + other + `","size":500100}}`}
		}
		return &testutil.FakeAnswer{Status: 400, Body: `{"error":"bad file"}`}
	}
	fp.Mu.Unlock()
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	var last *restore.StopAfterError
	if !errors.As(res.Stopped, &last) || res.Failed != 4 || res.Remaining != 1 {
		t.Fatalf("result %+v", res)
	}
	if r := f.restore(f.cids[2], manifest.KindPinata); r == nil || !strings.Contains(r.Error, "instead of the original CID") {
		t.Fatalf("the wrong CID was not recorded: %+v", r)
	}
	if r := f.restore(f.cids[3], manifest.KindPinata); r == nil || r.Status != manifest.RestoreFailed {
		t.Fatalf("the third refusal was not recorded: %+v", r)
	}
}

// With several workers and every read-back refused, the run stops, and
// records no more failures than the stop and the files under way when it
// came.
func TestPinataBreakerStopsSeveralWorkers(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	var items []pnItem
	for i := range 40 {
		items = append(items, pnFile(int64(1400+i), 1000+i, testutil.KuboDefault, "pinned"))
	}
	f := pnFolder(t, items...)
	answering(fp, "gateway", always, testutil.FakeAnswer{Status: 401, Body: "Unauthorized", Header: textPlain})
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 4)
	var last *restore.StopAfterError
	if !errors.As(res.Stopped, &last) {
		t.Fatalf("the run did not stop: %+v", res)
	}
	if res.Failed < 3 || res.Failed > 3+4 {
		t.Fatalf("recorded %d failures: %+v", res.Failed, res)
	}
}

// Before each pause to ask Pinata again, the destination says why and
// for how long, in words that hold nothing from the answer.
func TestPinataTellsWhyItWaitsToAskAgain(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	n := 0
	fp.Mu.Lock()
	fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
		if kind != "list" {
			return nil
		}
		switch n++; n {
		case 1:
			return &testutil.FakeAnswer{Status: 429, Body: `{"error":"slow down ` + pnJWT + `"}`}
		case 2:
			return &testutil.FakeAnswer{Status: 503, Body: `{"error":"unavailable"}`}
		}
		return nil
	}
	fp.Mu.Unlock()
	d := pnDest(fp, pnJWT)
	var mu sync.Mutex
	var whys []string
	d.OnWait = func(why string, wait time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		whys = append(whys, fmt.Sprintf("%s for %s", why, wait))
	}
	if err := d.Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(whys) != 2 || !strings.HasPrefix(whys[0], "Pinata asked this program to slow down") ||
		!strings.HasPrefix(whys[1], "Pinata answered with a server error (HTTP 503)") {
		t.Fatalf("told %q", whys)
	}
	for _, w := range whys {
		noPnSecret(t, "the reason for waiting", w)
	}
}

// The creation time in an answer must be no earlier than shortly before
// the upload began on this computer's clock and, when the answer has a
// Date header, on Pinata's clock too. A file made an hour earlier is never
// deleted, whichever clock is wrong.
func TestPinataDeleteChecksTheCreationTimeOnBothClocks(t *testing.T) {
	now := time.Now().UTC()
	stamp := func(t time.Time) string { return t.Format("2006-01-02T15:04:05.000Z") }
	date := func(t time.Time) string { return t.Format(http.TimeFormat) }
	cases := []struct {
		name, created, date string
		why                 string // "" means the delete goes ahead
	}{
		{"both clocks agree", stamp(now), date(now), ""},
		{"Pinata's clock slow, the file an hour old", stamp(now.Add(-time.Hour)), date(now.Add(-2 * time.Hour)), "by this computer's clock"},
		{"Pinata's clock fast, the time by this clock", stamp(now), date(now.Add(time.Hour)), "by Pinata's own clock"},
		{"Pinata's clock fast, the time by its clock", stamp(now.Add(time.Hour)), date(now.Add(time.Hour)), ""},
		{"Pinata's clock a day fast, the file an hour old", stamp(now.Add(-time.Hour)), date(now.Add(24 * time.Hour)), "before this upload began"},
		{"no Date header, the file an hour old", stamp(now.Add(-time.Hour)), "", "by this computer's clock"},
		{"no Date header, the file new", stamp(now), "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fp := testutil.NewFakePinata(t, pnJWT)
			f := pnFolder(t, pnFile(1301, 1000, testutil.KuboDefault, "pinned"))
			userCID := fp.Add([]byte("the user's own file"), testutil.KuboCIDv1)
			fp.Mu.Lock()
			userID := fp.Files[0].ID
			// Not in the public list the walk reads.
			fp.Unlisted[userCID] = true
			fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
				if kind == "upload" {
					// An empty Date is sent as one that cannot be read,
					// which counts as none.
					return &testutil.FakeAnswer{Status: 200,
						Body:   fmt.Sprintf(`{"data":{"id":%q,"cid":%q,"name":%q,"size":40,"created_at":%q}}`, userID, userCID, f.cids[0], tc.created),
						Header: map[string]string{"Date": tc.date}}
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
			deletes := fp.CallCount("delete")
			if tc.why == "" {
				if deletes != 1 {
					t.Fatalf("not deleted: %v", err)
				}
				return
			}
			if deletes != 0 || !strings.Contains(err.Error(), tc.why) || !strings.Contains(err.Error(), "removing by hand") {
				t.Fatalf("Put: %v; %d deletes", err, deletes)
			}
		})
	}
}

// gatewayAfterFirst makes the fake's gateway answer every read after the
// first with a, so the first file is checked and every later one is not.
func gatewayAfterFirst(fp *testutil.FakePinata, a testutil.FakeAnswer) {
	reads := 0
	answering(fp, "gateway", func(*http.Request) bool {
		reads++
		return reads > 1
	}, a)
}

// A gateway that served files in the run and then refuses every read, as
// one whose allowance ran out might, stops the run at the tenth refusal
// in a row, with a note that says it served files earlier and may have
// stopped serving them. The same holds when it answers with other bytes.
func TestPinataGatewayThatStopsServingMidRunStopsAtTen(t *testing.T) {
	for name, a := range map[string]testutil.FakeAnswer{
		"refused":     {Status: 403, Body: "Forbidden", Header: textPlain},
		"other bytes": {Status: 200, Body: "<html><body>Bandwidth limit reached</body></html>", Header: map[string]string{"Content-Type": "text/html"}},
	} {
		t.Run(name, func(t *testing.T) {
			fp := testutil.NewFakePinata(t, pnJWT)
			var items []pnItem
			for i := range 12 {
				items = append(items, pnFile(int64(3000+i), 1000+i, testutil.KuboDefault, "pinned"))
			}
			f := pnFolder(t, items...)
			gatewayAfterFirst(fp, a)
			res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
			var last *restore.StopAfterError
			if !errors.As(res.Stopped, &last) || res.Pinned != 1 || res.Failed != 10 || res.Remaining != 1 {
				t.Fatalf("result %+v", res)
			}
			note := strings.ReplaceAll(last.Note, "\n", " ")
			for _, want := range []string{"served files earlier in this run", "10 files in a row", "gateway allowance for the month is used up",
				"One possible cause", "tries the other files first"} {
				if !strings.Contains(note, want) {
					t.Fatalf("note lacks %q:\n%s", want, last.Note)
				}
			}
		})
	}
}

// Nine refusals after a checked file, then a checked file, then nine more
// do not stop the run: a file checked in full starts the count again.
func TestPinataNineRefusalsThenACheckedFileDoNotStopTheRun(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	var items []pnItem
	for i := range 20 {
		items = append(items, pnFile(int64(3500+i), 1000+i, testutil.KuboDefault, "pinned"))
	}
	f := pnFolder(t, items...)
	good := map[string]bool{f.cids[0]: true, f.cids[10]: true}
	answering(fp, "gateway", func(r *http.Request) bool {
		for c := range good {
			if strings.HasSuffix(r.URL.Path, c) {
				return false
			}
		}
		return true
	}, testutil.FakeAnswer{Status: 403, Body: "Forbidden", Header: textPlain})
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Stopped != nil || res.Pinned != 2 || res.Failed != 18 {
		t.Fatalf("result %+v", res)
	}
}

// HTML files the gateway refuses after a checked file do not count toward
// the ten either.
func TestPinataHTMLRefusalsDoNotCountTowardTen(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	items := []pnItem{pnFile(3600, 1000, testutil.KuboDefault, "pinned")}
	for i := range 12 {
		items = append(items, htmlFile(100+i))
	}
	f := pnFolder(t, items...)
	gatewayAfterFirst(fp, testutil.FakeAnswer{Status: 403, Body: "Forbidden", Header: textPlain})
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Stopped != nil || res.Pinned != 1 || res.Failed != 12 {
		t.Fatalf("result %+v", res)
	}
}

// Pins an earlier run made and the confirm pass finds still there are not
// files read through the gateway in this run, so refusals of new files
// still stop the run at the third.
func TestPinataConfirmedPinsDoNotCountAsServedByTheGateway(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnFile(3700, 1000, testutil.KuboDefault, "pinned"), pnFile(3701, 1000, testutil.KuboDefault, "pinned"),
		pnFile(3702, 1000, testutil.KuboDefault, "pinned"), pnFile(3703, 1000, testutil.KuboDefault, "pinned"),
		pnFile(3704, 1000, testutil.KuboDefault, "pinned"))
	leave := map[string]*restore.NotSentError{}
	for _, c := range f.cids[1:] {
		leave[c] = &restore.NotSentError{Reason: manifest.NotSentUserChoice, Text: "not sent: you chose"}
	}
	if res, err := restore.Run(context.Background(), f.m, restore.Config{Dest: pnDest(fp, pnJWT), Concurrency: 1, Leave: leave}); err != nil || res.Pinned != 1 {
		t.Fatalf("first run %+v %v", res, err)
	}
	refusingAtGateway(fp, f.cids[1:], testutil.FakeAnswer{Status: 403, Body: "Forbidden", Header: textPlain})
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	var last *restore.StopAfterError
	if !errors.As(res.Stopped, &last) || res.StillPinned != 1 || res.Failed != 3 || res.Remaining != 1 {
		t.Fatalf("second run %+v", res)
	}
}

// An upload Pinata answers 429 is sent up to six times before the run
// stops; unlike a server error, a limit is not about the file.
func TestPinataUploadLimitedIsSentUpToSixTimes(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnFile(3800, 1000, testutil.KuboDefault, "pinned"))
	n := 0
	answering(fp, "upload", func(*http.Request) bool {
		n++
		return n <= 5
	}, testutil.FakeAnswer{Status: 429, Body: `{"error":"slow down"}`})
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Stopped != nil || res.Pinned != 1 || fp.CallCount("upload") != 6 {
		t.Fatalf("result %+v, %d uploads", res, fp.CallCount("upload"))
	}
}

// A run stopped while an upload waits to be sent again records nothing
// for that CID: the stop cut its retries short, so its last answer is not
// the end of it.
func TestPinataStopWhileAnUploadWaitsRecordsNothing(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnFile(3400, 1000, testutil.KuboDefault, "pinned"))
	answering(fp, "upload", always, testutil.FakeAnswer{Status: 502, Body: "bad gateway", Header: map[string]string{"Content-Type": "text/html"}})
	d := pnDest(fp, pnJWT)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.Wait = func(int) time.Duration { return time.Minute }
	d.OnWait = func(string, time.Duration) { cancel() }
	if _, err := restore.Run(ctx, f.m, restore.Config{Dest: d, Concurrency: 1}); err != nil {
		t.Fatal(err)
	}
	if r := f.restore(f.cids[0], manifest.KindPinata); r != nil || fp.CallCount("upload") != 1 {
		t.Fatalf("%d uploads, recorded %+v", fp.CallCount("upload"), r)
	}
}

// A run stopped while a read-back waits to be made again records nothing
// for that CID either.
func TestPinataStopWhileAReadBackWaitsRecordsNothing(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnFile(3410, 1000, testutil.KuboDefault, "pinned"))
	answering(fp, "gateway", always, testutil.FakeAnswer{Status: 500, Body: "Internal Server Error", Header: textPlain})
	d := pnDest(fp, pnJWT)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.Wait = func(int) time.Duration { return time.Minute }
	d.OnWait = func(string, time.Duration) { cancel() }
	if _, err := restore.Run(ctx, f.m, restore.Config{Dest: d, Concurrency: 1}); err != nil {
		t.Fatal(err)
	}
	if r := f.restore(f.cids[0], manifest.KindPinata); r != nil || fp.CallCount("gateway") != 1 {
		t.Fatalf("%d reads, recorded %+v", fp.CallCount("gateway"), r)
	}
}

// An SVG whose leading comment runs long is told by its bytes, not taken
// for HTML; an XHTML page, which begins like any XML, is HTML.
func TestPinataTellsHTMLFromItsBytes(t *testing.T) {
	svg := []byte("<!-- " + strings.Repeat("Licensed under CC BY 4.0. ", 25) + "-->\n<svg xmlns=\"http://www.w3.org/2000/svg\" width=\"10\" height=\"10\"><rect width=\"10\" height=\"10\"/></svg>\n")
	xhtml := func(n int) pnItem {
		page := fmt.Sprintf("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE html PUBLIC \"-//W3C//DTD XHTML 1.0 Strict//EN\" \"http://www.w3.org/TR/xhtml1/DTD/xhtml1-strict.dtd\">\n"+
			"<html xmlns=\"http://www.w3.org/1999/xhtml\"><head><title>Token %d</title></head><body><p>Token %d</p></body></html>\n", n, n)
		return pnItem{data: []byte(page), p: testutil.KuboDefault, state: "pinned"}
	}
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnItem{data: svg, p: testutil.KuboDefault, state: "pinned"}, xhtml(1), xhtml(2), xhtml(3))
	answering(fp, "gateway", always, testutil.FakeAnswer{Status: 403, Body: "Forbidden", Header: textPlain})
	pnRun(t, f, pnDest(fp, pnJWT), 1)
	if r := f.restore(f.cids[0], manifest.KindPinata); r == nil || strings.Contains(r.Error, "this file is HTML") {
		t.Fatalf("the SVG: %+v", r)
	}
	for _, c := range f.cids[1:] {
		if r := f.restore(c, manifest.KindPinata); r == nil || !strings.Contains(r.Error, "this file is HTML") {
			t.Fatalf("an XHTML page: %+v", r)
		}
	}
}
