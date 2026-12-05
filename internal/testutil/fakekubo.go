package testutil

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/crypto2099/repinit/internal/carfile"
)

// FakeKubo is a Kubo node's RPC API that keeps imported CARs in memory. It
// answers the calls repinit makes, the way Kubo 0.34 does, and can be told
// to misbehave. Lock Mu to read or change its fields while it serves.
type FakeKubo struct {
	T      testing.TB
	Srv    *httptest.Server
	PeerID string

	Mu      sync.Mutex
	Held    map[string][]byte // root CID to the CAR the node can export
	Pinned  map[string]bool
	Imports []string          // roots, in import order
	PinErr  map[string]string // PinErrorMsg dag/import reports for a root
	Corrupt map[string]bool   // export a damaged block
	DropPin map[string]bool   // import, but never list the pin
	Exports int
	Offline int // exports asked to stay offline
	// Password, if set, is the bearer token every call must carry.
	Password string
	// DiskFull makes dag/import fail the way Kubo does when its disk is full.
	DiskFull bool
	// DieOnExport makes the node fail partway through the next export and
	// then stop answering, as a node that crashes or is shut down would.
	DieOnExport bool
	Dead        bool
}

// NewFakeKubo starts a fake node, closed when the test ends.
func NewFakeKubo(t testing.TB) *FakeKubo {
	n := &FakeKubo{
		T: t, PeerID: "12D3KooWFakeFakeFakeFakeFakeFakeFakeFakeFakeFakeFake",
		Held: map[string][]byte{}, Pinned: map[string]bool{}, PinErr: map[string]string{},
		Corrupt: map[string]bool{}, DropPin: map[string]bool{},
	}
	n.Srv = httptest.NewServer(http.HandlerFunc(n.serve))
	t.Cleanup(n.Srv.Close)
	return n
}

// URL is the node's API address.
func (n *FakeKubo) URL() string { return n.Srv.URL }

func kuboError(w http.ResponseWriter, msg string) {
	w.WriteHeader(http.StatusInternalServerError)
	json.NewEncoder(w).Encode(map[string]any{"Message": msg, "Code": 0, "Type": "error"})
}

func (n *FakeKubo) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	n.Mu.Lock()
	defer n.Mu.Unlock()
	if n.Dead {
		panic(http.ErrAbortHandler) // drops the connection without an answer
	}
	if n.Password != "" && r.Header.Get("Authorization") != "Bearer "+n.Password {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	arg := r.URL.Query().Get("arg")
	switch r.URL.Path {
	case "/api/v0/version":
		w.Write([]byte(`{"Version":"0.34.1","Commit":"","Repo":"16"}`))
	case "/api/v0/id":
		json.NewEncoder(w).Encode(map[string]any{"ID": n.PeerID})
	case "/api/v0/pin/add":
		// The fake has no network to search, so it pins only what it holds.
		if _, ok := n.Held[arg]; !ok {
			kuboError(w, "context deadline exceeded")
			return
		}
		n.Pinned[arg] = true
		w.Write([]byte(`{"Pins":["` + arg + `"]}` + "\n"))
	case "/api/v0/dag/import":
		if r.URL.Query().Get("pin-roots") != "true" {
			n.T.Errorf("dag/import without pin-roots=true: %s", r.URL)
		}
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		part, err := multipart.NewReader(r.Body, params["boundary"]).NextPart()
		if err != nil {
			kuboError(w, err.Error())
			return
		}
		car, _ := io.ReadAll(part)
		if n.DiskFull {
			kuboError(w, "write /data/ipfs/blocks/XY/CIQ.data: no space left on device")
			return
		}
		tmp := filepath.Join(n.T.TempDir(), "import.car")
		os.WriteFile(tmp, car, 0o644)
		st, roots, err := carfile.IndexCAR(tmp)
		if err != nil {
			kuboError(w, err.Error())
			return
		}
		st.Close()
		root := roots[0].String()
		n.Imports = append(n.Imports, root)
		n.Held[root] = car
		msg := n.PinErr[root]
		if msg == "" && !n.DropPin[root] {
			n.Pinned[root] = true
		}
		json.NewEncoder(w).Encode(map[string]any{"Root": map[string]any{"Cid": map[string]string{"/": root}, "PinErrorMsg": msg}})
	case "/api/v0/pin/ls":
		if !n.Pinned[arg] {
			kuboError(w, "path '/ipfs/"+arg+"' is not pinned")
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"Keys": map[string]any{arg: map[string]string{"Type": "recursive"}}})
	case "/api/v0/dag/export":
		n.Exports++
		if r.URL.Query().Get("offline") == "true" {
			n.Offline++
		}
		car, ok := n.Held[arg]
		if !ok {
			kuboError(w, "block was not found locally (offline)")
			return
		}
		if n.Corrupt[arg] {
			car = bytes.Clone(car)
			car[len(car)-1] ^= 0xff
		}
		if n.DieOnExport {
			w.Write(car[:len(car)/2])
			w.(http.Flusher).Flush()
			n.Dead = true
			panic(http.ErrAbortHandler)
		}
		w.Write(car)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}
