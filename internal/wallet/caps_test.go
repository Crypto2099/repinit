package wallet

import (
	"testing"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/crypto2099/repinit/internal/manifest"
)

func sum(t *testing.T, key string) mh.Multihash {
	h, err := mh.Sum([]byte(key), mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// All four answers to the two size questions, over a wallet with a 150 MB
// image and a 1.16 GB other reference, and one CID that both kinds name.
func TestTheTwoCapsApplyToTheirOwnReferences(t *testing.T) {
	const mb = 1_000_000
	mk := func(key string, size int, base, other bool) (*btarget, *checkRec) {
		c := cid.NewCidV1(cid.Raw, sum(t, key))
		return &btarget{Key: canonical(c), Root: c, asked: true, base: base, other: other},
			&checkRec{Key: canonical(c), Found: true, End: c.String(), Kind: "file", DAGBytes: uint64(size)}
	}
	img, imgRec := mk("image", 150*mb, true, false)
	zip, zipRec := mk("zip", 1160*mb, false, true)
	// Two targets that end at one CID: a path into a folder named by an
	// image, and a reference that only an other field names.
	small, smallRec := mk("small", 50*mb, true, false)
	small2 := &btarget{Key: small.Key + "/other", Root: small.Root, asked: true, other: true}
	small2Rec := *smallRec
	small2Rec.Key = small2.Key
	p := &bplan{targets: []*btarget{img, zip, small, small2}}
	checks := map[string]*checkRec{img.Key: imgRec, zip.Key: zipRec, small.Key: smallRec, small2.Key: &small2Rec}
	for _, tc := range []struct {
		capBase, capOther  int64
		imgState, zipState string
	}{
		{100 * mb, 100 * mb, selTooLarge, selTooLarge},
		{0, 100 * mb, selBackup, selTooLarge},
		{100 * mb, 0, selTooLarge, selBackup},
		{0, 0, selBackup, selBackup},
	} {
		s := selectTargets(p, checks, tc.capBase, tc.capOther)
		if s.state[img.Key] != tc.imgState || s.state[zip.Key] != tc.zipState {
			t.Errorf("%d/%d: image %q, other %q", tc.capBase, tc.capOther, s.state[img.Key], s.state[zip.Key])
		}
		pin := func(k *btarget) *manifest.Pin { return &manifest.Pin{CID: k.Root.String()} }
		lim := limitFor(s)
		// The image is limited by the first answer only, the other
		// reference by the second only, and the CID both name by the larger.
		if tc.imgState == selBackup && lim(pin(img)) != tc.capBase {
			t.Errorf("%d/%d: image limit %d", tc.capBase, tc.capOther, lim(pin(img)))
		}
		if tc.zipState == selBackup && lim(pin(zip)) != tc.capOther {
			t.Errorf("%d/%d: other limit %d", tc.capBase, tc.capOther, lim(pin(zip)))
		}
		want := max(tc.capBase, tc.capOther)
		if tc.capBase == 0 || tc.capOther == 0 {
			want = 0
		}
		if got := lim(pin(small)); got != want {
			t.Errorf("%d/%d: shared CID limit %d, want %d", tc.capBase, tc.capOther, got, want)
		}
	}
}
