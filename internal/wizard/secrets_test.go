package wizard

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crypto2099/repinit/internal/testutil"
)

// filebaseShaped is shaped like a Filebase bucket token: base64 of an
// access key, a secret and a bucket name, separated by colons.
var filebaseShaped = base64.StdEncoding.EncodeToString([]byte("FBTESTKEY0123456789A:FilebaseTestSecret0123456789abcdefghijkl:wizard-test-bucket"))

// The API key and secret Pinata shows beside a key's JWT: 20 and 64
// lowercase hex characters.
var (
	pinataAPIKey    = "3f9a1c7e5b2d4f6a8c0e"
	pinataAPISecret = strings.Repeat("9f3e7a1c", 8)
)

// foreignSecrets are the program's secrets, and the other values Pinata
// shows beside its JWT, each shaped as pasted.
var foreignSecrets = map[secretKind]string{
	secretBlockfrost:   secretID,
	secretFilebase:     filebaseShaped,
	secretPinata:       pinataJWT,
	secretPinataInText: "Bearer " + pinataJWT,
	secretPinataKey:    pinataAPIKey,
	secretPinataSecret: pinataAPISecret,
}

// secretParts lists s and the parts of it that must not show anywhere.
func secretParts(s string) []string {
	out := []string{s}
	if parts := strings.Split(s, "."); len(parts) == 3 {
		out = append(out, parts...)
	}
	for _, jwt := range jwtInText.FindAllString(s, -1) {
		out = append(out, jwt)
		out = append(out, strings.Split(jwt, ".")...)
	}
	if raw, err := base64.StdEncoding.DecodeString(s); err == nil {
		for _, p := range strings.Split(string(raw), ":") {
			if len(p) >= 8 {
				out = append(out, p)
			}
		}
	}
	return out
}

// hidden fails if s or any part of it is in out or in a file under dir.
func hidden(t *testing.T, dir, out, s string) {
	t.Helper()
	for _, p := range secretParts(s) {
		if strings.Contains(out, p) {
			t.Errorf("the screen shows %q", p)
		}
		if dir != "" {
			noSecretIn(t, dir, p)
		}
	}
}

func TestSecretShapes(t *testing.T) {
	cases := map[string]secretKind{
		secretID: secretBlockfrost,
		"mainnetAbCdEf0123456789AbCdEf0123456789": secretBlockfrost,
		filebaseShaped:                                secretFilebase,
		`"` + filebaseShaped + `"`:                    secretFilebase,
		pinataJWT:                                     secretPinata,
		"  " + pinataJWT + " ":                        secretPinata,
		"Bearer " + pinataJWT:                         secretPinataInText,
		"JWT: " + pinataJWT:                           secretPinataInText,
		pinataJWT + ".":                               secretPinataInText,
		`"` + pinataJWT + `"`:                         secretPinataInText,
		"export KEY=" + pinataJWT + ";":               secretPinataInText,
		pinataAPIKey:                                  secretPinataKey,
		" " + pinataAPIKey + " ":                      secretPinataKey,
		pinataAPISecret:                               secretPinataSecret,
		strings.ToUpper(pinataAPIKey):                 secretPinataKey,
		strings.ToUpper(pinataAPISecret):              secretPinataSecret,
		"0x" + pinataAPISecret:                        secretPinataSecret,
		`"0X` + strings.ToUpper(pinataAPIKey) + `"`:   secretPinataKey,
		"API Secret: " + pinataAPISecret:              secretPinataSecret,
		"api key:" + pinataAPIKey:                     secretPinataKey,
		"API Key = " + pinataAPIKey:                   secretPinataKey,
		pinataAPIKey + ":5001":                        secretPinataKey,
		"http://" + pinataAPIKey + ":5001/":           secretPinataKey,
		pinataAPIKey + " " + pinataAPISecret:          secretPinataSecret,
		"JWT: " + pinataJWT + " (shown once)":         secretPinataInText,
		strings.Replace(pinataJWT, ".", ".\n", 1):     secretPinataInText,
		strings.Replace(pinataJWT, ".", " . ", 2):     secretPinataInText,
		"a1b2c3d4e5f6a7b8c9d0":                        secretPinataKey, // refused unless the folder exists
		"backup a1b2c3d4e5f6a7b8c9d0":                 notASecret,
		"20261209153000123456":                        notASecret, // digits only, a date and time
		"abcdefabcdefabcdefab":                        notASecret, // letters only
		"/home/adam/Documents/blockfrost-ipfs-backup": notASecret,
		`C:\Users\Adam\Documents\backup`:              notASecret,
		"node.example.com:5001":                       notASecret,
		"/dns4/my.node.lan/tcp/5001":                  notASecret,
		"abcdABCDabcdABCDabcdABCD":                    notASecret,
		"  " + secretID + "  ":                        secretBlockfrost,
		base64.StdEncoding.EncodeToString([]byte("A1B2C3D4E5F6G7H8I9J0:wJalrXUtnFEMIK7MDENGbPxRfiCYEXAMPLEKEY12:my.nft-bucket")):                         secretFilebase,
		strings.TrimRight(base64.StdEncoding.EncodeToString([]byte("A1B2C3D4E5F6G7H8I9J0:wJalrXUtnFEMIK7MDENGbPxRfiCYEXAMPLEKEY12:my.nft-bucket")), "="): secretFilebase,
		fbToken:                              notASecret, // the tests' own token, not of Filebase's shape
		"192.168.1.20:5001":                  notASecret,
		"my.node.lan":                        notASecret,
		"node.local:5001":                    notASecret,
		"http://127.0.0.1:5001":              notASecret,
		"~/Documents/blockfrost-ipfs-backup": notASecret,
		`C:\Users\me\backup`:                 notASecret,
		"":                                   notASecret,
		"hunter2":                            notASecret,
	}
	for s, want := range cases {
		if got := secretShape(s); got != want {
			t.Errorf("secretShape(%q) = %v, want %v", s, got, want)
		}
	}
}

// A secret typed at the folder prompt, or given as the folder, never
// becomes a folder, on screen, on disk or in the log.
func TestFolderPromptRefusesEverySecret(t *testing.T) {
	for kind, s := range foreignSecrets {
		t.Run(kind.name(), func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			wd := t.TempDir()
			t.Chdir(wd)
			var out bytes.Buffer
			want := filepath.Join(home, "chosen")
			dir, err := chooseDir(NewTestUI(strings.NewReader(s+"\n"+want+"\n"), &out), "")
			if err != nil {
				t.Fatal(err)
			}
			if dir != want {
				t.Errorf("folder %q, want %q", dir, want)
			}
			if !strings.Contains(out.String(), "That looks like your "+kind.name()+", not a folder, so it was\nnot sent anywhere.") {
				t.Errorf("output:\n%s", out.String())
			}
			hidden(t, "", out.String(), s)
			for _, root := range []string{home, wd} {
				filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
					for _, part := range secretParts(s) {
						if strings.Contains(p, part) {
							t.Errorf("a path holds the secret: %s", p)
						}
					}
					return nil
				})
			}

			out.Reset()
			if _, err := chooseDir(NewTestUI(strings.NewReader(""), &out), s); err == nil || strings.Contains(err.Error(), s) {
				t.Errorf("given as the folder: err %v", err)
			}
			hidden(t, "", out.String(), s)
			if entries, _ := os.ReadDir(wd); len(entries) != 0 {
				t.Errorf("a folder was made: %v", entries)
			}
		})
	}
}

// recordingProxy forwards to target and records every request's headers
// and path.
func recordingProxy(t *testing.T, target string) (*httptest.Server, func() []string) {
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	rp := httputil.NewSingleHostReverseProxy(u)
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		var b strings.Builder
		r.Header.Write(&b)
		seen = append(seen, r.URL.String()+"\n"+b.String())
		mu.Unlock()
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func notSent(t *testing.T, seen []string, s string) {
	t.Helper()
	for _, r := range seen {
		for _, p := range secretParts(s) {
			if strings.Contains(r, p) {
				t.Errorf("a request carried %q:\n%s", p, r)
				return
			}
		}
	}
}

func TestProjectIDPromptRefusesOtherSecrets(t *testing.T) {
	for _, kind := range []secretKind{secretFilebase, secretPinata, secretPinataInText, secretPinataKey, secretPinataSecret} {
		t.Run(kind.name(), func(t *testing.T) {
			s := foreignSecrets[kind]
			bf, seen := recordingProxy(t, twoFiles(t).URL)
			dir := t.TempDir()
			out := runNew(t, Options{Dir: dir, Kubo: "none", Filebase: "none", Pinata: "none", BlockfrostURL: bf.URL}, s+"\n"+secretID+"\n")
			if !strings.Contains(out, "That looks like your "+kind.name()+", not a Blockfrost project ID, so it was\nnot sent anywhere.") {
				t.Errorf("output:\n%s", out)
			}
			if !strings.Contains(out, "Backed up and checked: 2 of 2") {
				t.Errorf("the right ID did not go on to work:\n%s", out)
			}
			hidden(t, dir, out, s)
			notSent(t, seen(), s)
		})
	}
}

func TestNodeAddressPromptRefusesEverySecret(t *testing.T) {
	for kind, s := range foreignSecrets {
		t.Run(kind.name(), func(t *testing.T) {
			bf := twoFiles(t)
			gone := httptest.NewServer(http.NotFoundHandler())
			gone.Close()
			dir := t.TempDir()
			// The ID; yes to a node elsewhere; the secret by mistake; an
			// address that does not answer; no to trying another.
			out := runNew(t, Options{Dir: dir, LocalNode: gone.URL, Filebase: "none", Pinata: "none", BlockfrostURL: bf.URL},
				secretID+"\ny\n"+s+"\n"+gone.URL+"\nn\n")
			if !strings.Contains(out, "That looks like your "+kind.name()+", not a node address, so it was\nnot sent anywhere.") {
				t.Errorf("output:\n%s", out)
			}
			hidden(t, dir, out, s)
		})
	}
}

// A secret of another kind pasted as the node's API password is not sent
// to the node. A password of hex characters is one a user may well have
// set, so Pinata's API key and secret shapes are not refused there.
func TestNodePasswordPromptRefusesEverySecret(t *testing.T) {
	const password = "node-password-for-tests"
	for kind, s := range foreignSecrets {
		if kind == secretPinataKey || kind == secretPinataSecret {
			continue
		}
		t.Run(kind.name(), func(t *testing.T) {
			var mu sync.Mutex
			var auths []string
			node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				auths = append(auths, r.Header.Get("Authorization"))
				mu.Unlock()
				if r.Header.Get("Authorization") != "Bearer "+password {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				io.WriteString(w, `{"Version":"0.42.0"}`)
			}))
			t.Cleanup(node.Close)
			var out bytes.Buffer
			u := NewTestUI(strings.NewReader(s+"\n"+password+"\n"), &out)
			kc, _, err := chooseKubo(context.Background(), u, node.URL, node.URL, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil || kc == nil {
				t.Fatalf("node not connected: %v\n%s", err, out.String())
			}
			if !strings.Contains(out.String(), "That looks like your "+kind.name()+", not a node password, so it was\nnot sent anywhere.") {
				t.Errorf("output:\n%s", out.String())
			}
			hidden(t, "", out.String(), s)
			mu.Lock()
			defer mu.Unlock()
			for _, a := range auths {
				for _, p := range secretParts(s) {
					if strings.Contains(a, p) {
						t.Errorf("the node was sent %q", p)
					}
				}
			}
		})
	}
}

func TestFilebasePromptRefusesOtherSecrets(t *testing.T) {
	for _, kind := range []secretKind{secretBlockfrost, secretPinata, secretPinataInText, secretPinataKey, secretPinataSecret} {
		t.Run(kind.name(), func(t *testing.T) {
			s := foreignSecrets[kind]
			bf := twoFiles(t)
			var mu sync.Mutex
			var seen []string
			fb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				var b strings.Builder
				r.Header.Write(&b)
				seen = append(seen, r.URL.String()+"\n"+b.String())
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(401)
				io.WriteString(w, `{"Message":"api key does not exist"}`)
			}))
			t.Cleanup(fb.Close)
			dir := t.TempDir()
			// The project ID; yes to Filebase; the secret by mistake;
			// Enter to skip.
			out := runNew(t, Options{Dir: dir, Kubo: "none", Pinata: "none", BlockfrostURL: bf.URL, FilebaseURL: fb.URL},
				secretID+"\ny\n"+s+"\n\n")
			if !strings.Contains(out, "That looks like your "+kind.name()+", not a Filebase token, so it was\nnot sent anywhere.") {
				t.Errorf("output:\n%s", out)
			}
			hidden(t, dir, out, s)
			mu.Lock()
			defer mu.Unlock()
			notSent(t, seen, s)
			if len(seen) != 0 {
				t.Errorf("%d requests went to Filebase", len(seen))
			}
		})
	}
}

func TestPinataPromptRefusesOtherSecrets(t *testing.T) {
	for _, kind := range []secretKind{secretBlockfrost, secretFilebase} {
		t.Run(kind.name(), func(t *testing.T) {
			s := foreignSecrets[kind]
			bf := twoFiles(t)
			fp := testutil.NewFakePinata(t, pinataJWT)
			dir := t.TempDir()
			// The project ID; yes to Pinata; the secret by mistake; Enter
			// to skip.
			out := runNew(t, pinataOpts(dir, bf.URL, fp), secretID+"\ny\n"+s+"\n\n")
			if !strings.Contains(out, "That looks like your "+kind.name()+", not a Pinata key, so it was\nnot sent anywhere.") {
				t.Errorf("output:\n%s", out)
			}
			hidden(t, dir, out, s)
			fp.Mu.Lock()
			defer fp.Mu.Unlock()
			if len(fp.Calls) != 0 {
				t.Errorf("%d requests went to Pinata", len(fp.Calls))
			}
		})
	}
}

// The API key or secret pasted with its label, as Pinata's copy-all
// button gives it, is not a password, and is not sent to the node.
func TestNodePasswordPromptRefusesLabelledKeys(t *testing.T) {
	const password = "node-password-for-tests"
	for _, s := range []string{"API Secret: " + pinataAPISecret, "API Key: " + pinataAPIKey, pinataAPIKey + " " + pinataAPISecret} {
		var mu sync.Mutex
		var auths []string
		node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			auths = append(auths, r.Header.Get("Authorization"))
			mu.Unlock()
			if r.Header.Get("Authorization") != "Bearer "+password {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			io.WriteString(w, `{"Version":"0.42.0"}`)
		}))
		var out bytes.Buffer
		u := NewTestUI(strings.NewReader(s+"\n"+password+"\n"), &out)
		kc, _, err := chooseKubo(context.Background(), u, node.URL, node.URL, slog.New(slog.NewTextHandler(io.Discard, nil)))
		node.Close()
		if err != nil || kc == nil || !strings.Contains(out.String(), ", not a node password, so it was\nnot sent anywhere.") {
			t.Fatalf("%q: %v\n%s", s, err, out.String())
		}
		mu.Lock()
		for _, a := range auths {
			if strings.Contains(a, pinataAPIKey) || strings.Contains(a, pinataAPISecret) {
				t.Errorf("the node was sent %q", a)
			}
		}
		mu.Unlock()
	}
}

// A node password of 64 hex characters, as a random password often is,
// is sent to the node.
func TestNodePasswordMayBeHex(t *testing.T) {
	password := pinataAPISecret
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+password {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		io.WriteString(w, `{"Version":"0.42.0"}`)
	}))
	t.Cleanup(node.Close)
	var out bytes.Buffer
	u := NewTestUI(strings.NewReader(password+"\n"), &out)
	kc, _, err := chooseKubo(context.Background(), u, node.URL, node.URL, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil || kc == nil {
		t.Fatalf("node not connected: %v\n%s", err, out.String())
	}
}

// A JWT pasted inside other text at the Pinata prompt is refused with
// words that say to paste only the JWT, and nothing goes to Pinata.
func TestPinataPromptRefusesAJWTInsideOtherText(t *testing.T) {
	for name, s := range map[string]string{
		"bearer":                      "Bearer " + pinataJWT,
		"label with text after":       "JWT: " + pinataJWT + " (shown once)",
		"label with a trailing point": "JWT: " + pinataJWT + ".",
		"trailing period":             pinataJWT + ".",
		"quoted":                      `"` + pinataJWT + `"`,
	} {
		t.Run(name, func(t *testing.T) {
			bf := twoFiles(t)
			fp := testutil.NewFakePinata(t, pinataJWT)
			dir := t.TempDir()
			// The project ID; yes to Pinata; the paste; Enter to skip.
			out := runNew(t, pinataOpts(dir, bf.URL, fp), secretID+"\ny\n"+s+"\n\n")
			if !strings.Contains(out, "That has a Pinata JWT inside other text, so it was not sent anywhere.\nPaste only the JWT") {
				t.Errorf("output:\n%s", out)
			}
			hidden(t, dir, out, s)
			fp.Mu.Lock()
			defer fp.Mu.Unlock()
			if len(fp.Calls) != 0 {
				t.Errorf("%d requests went to Pinata", len(fp.Calls))
			}
		})
	}
}

// Pinata's API key or secret pasted at the Pinata prompt is refused with
// words that say which of the three values Pinata shows is wanted.
func TestPinataPromptAsksForTheJWTNotTheAPIKeyOrSecret(t *testing.T) {
	for which, s := range map[string]string{"API key": pinataAPIKey, "API secret": pinataAPISecret} {
		t.Run(which, func(t *testing.T) {
			bf := twoFiles(t)
			fp := testutil.NewFakePinata(t, pinataJWT)
			dir := t.TempDir()
			out := runNew(t, pinataOpts(dir, bf.URL, fp), secretID+"\ny\n"+s+"\n\n")
			for _, want := range []string{"That looks like the " + which + " Pinata shows beside the JWT, so it was not\nsent anywhere.",
				"it shows three values: an API key,\nan API secret and a JWT. This program needs the JWT"} {
				if !strings.Contains(out, want) {
					t.Errorf("output lacks %q:\n%s", want, out)
				}
			}
			hidden(t, dir, out, s)
			fp.Mu.Lock()
			defer fp.Mu.Unlock()
			if len(fp.Calls) != 0 {
				t.Errorf("%d requests went to Pinata", len(fp.Calls))
			}
		})
	}
}

// The answers that belong at each prompt are kept: a Filebase token at
// the Filebase prompt is sent to Filebase, and a project ID with spaces
// around it is used.
func TestAnswersThatBelongAtAPromptAreKept(t *testing.T) {
	t.Run("Filebase token", func(t *testing.T) {
		bf := twoFiles(t)
		var mu sync.Mutex
		var auths []string
		fb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			auths = append(auths, r.Header.Get("Authorization"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			io.WriteString(w, `{"Message":"api key does not exist"}`)
		}))
		t.Cleanup(fb.Close)
		dir := t.TempDir()
		out := runNew(t, Options{Dir: dir, Kubo: "none", Pinata: "none", BlockfrostURL: bf.URL, FilebaseURL: fb.URL},
			secretID+"\ny\n"+filebaseShaped+"\n\n")
		if strings.Contains(out, "That looks like") || !strings.Contains(out, "Filebase did not accept that token") {
			t.Errorf("output:\n%s", out)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(auths) == 0 || auths[0] != "Bearer "+filebaseShaped {
			t.Errorf("Filebase was sent %q", auths)
		}
	})
	t.Run("project ID with spaces", func(t *testing.T) {
		bf := twoFiles(t)
		dir := t.TempDir()
		out := runNew(t, Options{Dir: dir, Kubo: "none", Filebase: "none", Pinata: "none", BlockfrostURL: bf.URL}, "  "+secretID+"  \n")
		if strings.Contains(out, "That looks like") || !strings.Contains(out, "Backed up and checked: 2 of 2") {
			t.Errorf("output:\n%s", out)
		}
	})
}

// A wait before asking Pinata again is shown on screen, one line for
// each, without the JWT.
func TestPinataWaitIsShownOnScreen(t *testing.T) {
	old := waitNoteAfter
	waitNoteAfter = 0
	t.Cleanup(func() { waitNoteAfter = old })
	bf := twoFiles(t)
	fp := testutil.NewFakePinata(t, pinataJWT)
	n := 0
	fp.Mu.Lock()
	fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
		if kind == "list" {
			if n++; n == 1 {
				return &testutil.FakeAnswer{Status: 429, Body: `{"error":"slow down"}`}
			}
		}
		return nil
	}
	fp.Mu.Unlock()
	dir := t.TempDir()
	opt := pinataOpts(dir, bf.URL, fp)
	opt.PinataRetryWait = func(int) time.Duration { return time.Millisecond }
	out := runNew(t, opt, secretID+"\ny\n"+pinataJWT+"\n\n\n")
	if strings.Count(out, "Pinata asked this program to slow down, so this program waits") != 1 {
		t.Errorf("output:\n%s", out)
	}
	if !strings.Contains(out, "Pinata accepted the key.") {
		t.Errorf("the key check did not go on:\n%s", out)
	}
	hidden(t, dir, out, pinataJWT)
}

// Pinata's button that copies all three values of a key gives labelled
// lines, each arriving as its own answer: the API key's and API secret's
// lines are refused without using up a try, and the JWT's line is taken
// as the JWT.
func TestPinataPromptTakesTheJWTLineOfACopiedKey(t *testing.T) {
	bf := twoFiles(t)
	fp := testutil.NewFakePinata(t, pinataJWT)
	dir := t.TempDir()
	keyLine, secretLine := "API Key: "+pinataAPIKey, "API Secret: "+pinataAPISecret
	// The project ID; yes to Pinata; a wrong paste, which uses up a try;
	// the key and secret lines; another wrong paste; the copied key's
	// three lines, the last of which is the third try; Enter for the free
	// plan; Enter to upload.
	out := runNew(t, pinataOpts(dir, bf.URL, fp), secretID+"\ny\n"+
		"hunter2\n"+keyLine+"\n"+secretLine+"\nhunter2\n"+keyLine+"\n"+secretLine+"\nJWT: "+pinataJWT+"\n\n\n")
	for _, want := range []string{
		"That line is the API key, which Pinata copies together with the JWT. It\nwas not sent anywhere. Only the JWT is wanted here",
		"That line is the API secret, which Pinata copies together with the JWT.",
		"Pinata accepted the key.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Not using Pinata.") || strings.Contains(out, "Pinata did not accept that key") {
		t.Errorf("the labelled lines used up tries, or were sent:\n%s", out)
	}
	for _, s := range []string{pinataAPIKey, pinataAPISecret} {
		hidden(t, dir, out, s)
	}
	hidden(t, dir, out, pinataJWT)
}

// Near-misses of the API key and secret shapes are refused at the node
// address prompt like the values themselves.
func TestNodeAddressPromptRefusesNearMisses(t *testing.T) {
	for name, s := range map[string]string{
		"upper case":   strings.ToUpper(pinataAPISecret),
		"0x":           "0x" + pinataAPISecret,
		"labelled":     "API Secret: " + pinataAPISecret,
		"key as host":  pinataAPIKey + ":5001",
		"key with url": "http://" + pinataAPIKey + ":5001/",
	} {
		t.Run(name, func(t *testing.T) {
			bf := twoFiles(t)
			gone := httptest.NewServer(http.NotFoundHandler())
			gone.Close()
			dir := t.TempDir()
			out := runNew(t, Options{Dir: dir, LocalNode: gone.URL, Filebase: "none", Pinata: "none", BlockfrostURL: bf.URL},
				secretID+"\ny\n"+s+"\n"+gone.URL+"\nn\n")
			if !strings.Contains(out, ", not a node address, so it was\nnot sent anywhere.") {
				t.Errorf("output:\n%s", out)
			}
			for _, p := range []string{s, pinataAPIKey, pinataAPISecret, strings.ToUpper(pinataAPISecret)} {
				if strings.Contains(out, p) {
					t.Errorf("the screen shows %q", p)
				}
				noSecretIn(t, dir, p)
			}
		})
	}
}

// A folder named like Pinata's API key or secret is used when it already
// exists, since it can be a real folder; given with -dir or typed. A
// folder named like any other secret is refused even when it exists.
func TestFolderNamedLikeAKeyIsUsedWhenItExists(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	wd := t.TempDir()
	t.Chdir(wd)
	for _, name := range []string{pinataAPIKey, pinataAPISecret, strings.ToUpper(pinataAPIKey)} {
		if _, err := chooseDir(NewTestUI(strings.NewReader(""), io.Discard), name); err == nil {
			t.Fatalf("%s: a folder that does not exist was used", name)
		}
	}
	for _, name := range []string{pinataAPIKey, pinataAPISecret, pinataJWT, secretID} {
		os.Mkdir(filepath.Join(wd, name), 0o755)
	}
	for _, name := range []string{pinataAPIKey, pinataAPISecret} {
		dir, err := chooseDir(NewTestUI(strings.NewReader(""), io.Discard), name)
		if err != nil || dir != filepath.Join(wd, name) {
			t.Fatalf("given %s: %q %v", name, dir, err)
		}
		var out bytes.Buffer
		dir, err = chooseDir(NewTestUI(strings.NewReader(name+"\n"), &out), "")
		if err != nil || dir != filepath.Join(wd, name) || strings.Contains(out.String(), "That looks like") {
			t.Fatalf("typed %s: %q %v\n%s", name, dir, err, out.String())
		}
	}
	for _, name := range []string{pinataJWT, secretID} {
		if _, err := chooseDir(NewTestUI(strings.NewReader(""), io.Discard), name); err == nil {
			t.Fatalf("a folder named like a %v was used", secretShape(name).name())
		}
	}
}
