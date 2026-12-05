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

	"github.com/ipfs/go-cid"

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

	// Blocks holds every block of every imported CAR, by CID string, for
	// block/get.
	Blocks map[string][]byte
	// NoBlock makes block/get fail for these block CIDs.
	NoBlock map[string]bool
	// BlockGets counts block/get calls.
	BlockGets int
	// Filebase makes the fake answer only the calls Filebase's RPC API
	// lists (no id and no dag/export), with the answers Filebase gave on
	// 2026-12-05 where they differ from Kubo's.
	Filebase bool
	// Throttle makes the next calls answer HTTP 429, as a service that is
	// limiting requests does.
	Throttle int
	// NoRootLine makes dag/import answer 200 without reporting a root.
	NoRootLine bool
	// Hook, if set, is called with each call's path before it is answered.
	Hook func(path string)
}

// NewFakeKubo starts a fake node, closed when the test ends.
func NewFakeKubo(t testing.TB) *FakeKubo {
	n := &FakeKubo{
		T: t, PeerID: "12D3KooWFakeFakeFakeFakeFakeFakeFakeFakeFakeFakeFake",
		Held: map[string][]byte{}, Pinned: map[string]bool{}, PinErr: map[string]string{},
		Corrupt: map[string]bool{}, DropPin: map[string]bool{},
		Blocks: map[string][]byte{}, NoBlock: map[string]bool{},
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
	// Filebase answers version to any token or none; every other call
	// needs the bucket's token.
	open := n.Filebase && r.URL.Path == "/api/v0/version"
	if n.Password != "" && !open && r.Header.Get("Authorization") != "Bearer "+n.Password {
		w.WriteHeader(http.StatusUnauthorized)
		if n.Filebase {
			json.NewEncoder(w).Encode(map[string]any{"Message": "api key does not exist", "Code": 0, "Type": "error"})
		}
		return
	}
	if n.Hook != nil {
		n.Hook(r.URL.Path)
	}
	if n.Throttle > 0 {
		n.Throttle--
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	arg := r.URL.Query().Get("arg")
	if n.Filebase && (r.URL.Path == "/api/v0/id" || r.URL.Path == "/api/v0/dag/export") {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	switch r.URL.Path {
	case "/api/v0/version":
		if n.Filebase {
			w.Write([]byte(`{"Commit":"","Golang":"No","Repo":"RPC","System":"Filebase","Version":"1.0.0"}`))
			return
		}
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
		root := roots[0].String()
		_, werr := carfile.Walk(roots[0], st, func(c cid.Cid, data []byte) error {
			n.Blocks[c.String()] = data
			return nil
		})
		st.Close()
		if werr != nil {
			kuboError(w, werr.Error())
			return
		}
		n.Imports = append(n.Imports, root)
		n.Held[root] = car
		msg := n.PinErr[root]
		if msg == "" && !n.DropPin[root] {
			n.Pinned[root] = true
		}
		if n.NoRootLine {
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"Root": map[string]any{"Cid": map[string]string{"/": root}, "PinErrorMsg": msg}})
	case "/api/v0/block/get":
		n.BlockGets++
		data, ok := n.Blocks[arg]
		if !ok || n.NoBlock[arg] {
			if n.Filebase {
				kuboError(w, "Unable to retrieve content within timeout period: no providers found for the CID (phase: provider discovery)")
				return
			}
			kuboError(w, "block not found")
			return
		}
		if n.Corrupt[arg] {
			data = bytes.Clone(data)
			data[len(data)-1] ^= 0xff
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write(data)
	case "/api/v0/pin/ls":
		if !n.Pinned[arg] {
			if n.Filebase {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]any{"Message": "path '" + arg + "' is not pinned", "Code": 1, "Type": "error"})
				return
			}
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
