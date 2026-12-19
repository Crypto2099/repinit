package mediatype

import (
	"archive/zip"
	"bytes"
	"math/rand"
	"strings"
	"testing"
)

func pad(b []byte, n int) []byte {
	out := make([]byte, n)
	copy(out, b)
	return out
}

func ftyp(major string, compat ...string) []byte {
	size := 16 + 4*len(compat)
	b := []byte{byte(size >> 24), byte(size >> 16), byte(size >> 8), byte(size)}
	b = append(b, "ftyp"...)
	b = append(b, major...)
	b = append(b, 0, 0, 0, 0)
	for _, c := range compat {
		b = append(b, c...)
	}
	return append(b, pad(nil, 32)...)
}

func epub(t *testing.T, mimetype string, storeFirst bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	h := &zip.FileHeader{Name: "mimetype", Method: zip.Store}
	if !storeFirst {
		f, _ := w.Create("other.txt")
		f.Write([]byte("x"))
	}
	f, err := w.CreateHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	f.Write([]byte(mimetype))
	f2, _ := w.Create("META-INF/container.xml")
	f2.Write([]byte("<container/>"))
	w.Close()
	return buf.Bytes()
}

// mp3 builds n MPEG-1 layer III 128 kbit/s 44.1 kHz frames.
func mp3(n int) []byte {
	var out []byte
	for i := 0; i < n; i++ {
		f := make([]byte, 417)
		copy(f, []byte{0xFF, 0xFB, 0x90, 0x00})
		out = append(out, f...)
	}
	return out
}

var signatures = []struct {
	name string
	head []byte
	want string
}{
	{"png", []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), "image/png"},
	{"jpeg", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 0x10, 'J', 'F', 'I', 'F'}, "image/jpeg"},
	{"gif", []byte("GIF89a\x01\x00\x01\x00"), "image/gif"},
	{"webp", []byte("RIFF\x24\x00\x00\x00WEBPVP8 "), "image/webp"},
	{"bmp", []byte("BM\x36\x00\x00\x00\x00\x00"), "image/bmp"},
	{"ico", []byte{0, 0, 1, 0, 1, 0, 16, 16}, "image/x-icon"},
	{"tiff le", []byte("II*\x00\x08\x00\x00\x00"), "image/tiff"},
	{"tiff be", []byte("MM\x00*\x00\x00\x00\x08"), "image/tiff"},
	{"svg plain", []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`), "image/svg+xml"},
	{"svg bom xml comment doctype", []byte("\xEF\xBB\xBF \n<?xml version=\"1.0\"?>\n<!-- c > -->\n<!DOCTYPE svg PUBLIC \"-//W3C//DTD SVG 1.1//EN\" \"x\" [ <!ENTITY a \"b>\"> ]>\n<svg\n width=\"1\"/>"), "image/svg+xml"},
	{"svg self closing", []byte("<svg/>"), "image/svg+xml"},
	{"mp4 isom", ftyp("isom", "isom", "mp42"), "video/mp4"},
	{"mp4 mp42", ftyp("mp42"), "video/mp4"},
	{"mp4 iso5", ftyp("iso5"), "video/mp4"},
	{"mp4 avc1", ftyp("avc1"), "video/mp4"},
	{"mp4 dash", ftyp("dash"), "video/mp4"},
	{"mp4 mmp4", ftyp("mmp4"), "video/mp4"},
	{"mp4 MSNV", ftyp("MSNV"), "video/mp4"},
	{"mp4 f4v", ftyp("f4v "), "video/mp4"},
	{"m4v", ftyp("M4V ", "M4V ", "mp42"), "video/mp4"},
	{"m4a", ftyp("M4A ", "M4A ", "mp42"), "audio/mp4"},
	{"quicktime", ftyp("qt  ", "qt  "), "video/quicktime"},
	{"heic", ftyp("heic", "mif1", "heic"), "image/heic"},
	{"heix", ftyp("heix"), "image/heic"},
	{"mif1", ftyp("mif1", "mif1", "heic"), "image/heic"},
	{"msf1", ftyp("msf1"), "image/heic"},
	{"avif", ftyp("avif", "mif1", "avif"), "image/avif"},
	{"avis", ftyp("avis"), "image/avif"},
	{"mif1 with avif compat", ftyp("mif1", "avif"), "image/avif"},
	{"unknown major, known compat", ftyp("zzzz", "isom"), "video/mp4"},
	{"webm", []byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F, 0x42, 0x86, 0x81}, "video/webm"},
	{"mp3 frames", mp3(3), "audio/mpeg"},
	{"mp3 id3", []byte("ID3\x03\x00\x00\x00\x00\x00\x00"), "audio/mpeg"},
	{"wav", []byte("RIFF\x24\x00\x00\x00WAVEfmt "), "audio/wav"},
	{"ogg", []byte("OggS\x00\x02\x00\x00"), "application/ogg"},
	{"flac", []byte("fLaC\x00\x00\x00\x22"), "audio/flac"},
	{"aiff", []byte("FORM\x00\x00\x00\x24AIFFCOMM"), "audio/aiff"},
	{"midi", []byte("MThd\x00\x00\x00\x06\x00\x01"), "audio/midi"},
	{"glb", []byte("glTF\x02\x00\x00\x00\x20\x00\x00\x00"), "model/gltf-binary"},
	{"pdf", []byte("%PDF-1.7\n"), "application/pdf"},
	{"zip", []byte("PK\x03\x04\x14\x00\x00\x00\x08\x00"), "application/zip"},
	{"gzip", []byte{0x1F, 0x8B, 0x08, 0, 0, 0, 0, 0}, "application/gzip"},
	{"rar", []byte("Rar!\x1A\x07\x00\xCF\x90"), "application/vnd.rar"},
	{"7z", []byte{0x37, 0x7A, 0xBC, 0xAF, 0x27, 0x1C, 0, 4}, "application/x-7z-compressed"},
	{"html", []byte("<!DOCTYPE html><html><body>hi</body></html>"), "text/html"},
	{"wasm", []byte("\x00asm\x01\x00\x00\x00"), "application/wasm"},
	{"ttf", []byte{0, 1, 0, 0, 0, 0x0F, 0, 0x80}, "font/ttf"},
	{"otf", []byte("OTTO\x00\x0F\x00\x80"), "font/otf"},
	{"woff", []byte("wOFF\x00\x01\x00\x00"), "font/woff"},
	{"woff2", []byte("wOF2\x00\x01\x00\x00"), "font/woff2"},
}

func TestDetect(t *testing.T) {
	for _, c := range signatures {
		t.Run(c.name, func(t *testing.T) {
			if got := Detect(c.head); got != c.want {
				t.Errorf("Detect = %q, want %q", got, c.want)
			}
			if _, ok := Ext(c.want); !ok {
				t.Errorf("%q has no extension", c.want)
			}
		})
	}
}

func TestDetectEPUB(t *testing.T) {
	if got := Detect(epub(t, "application/epub+zip", true)); got != "application/epub+zip" {
		t.Errorf("epub = %q", got)
	}
	if got := Detect(epub(t, "application/zip", true)); got != "application/zip" {
		t.Errorf("zip with other mimetype = %q", got)
	}
	if got := Detect(epub(t, "application/epub+zip", false)); got != "application/zip" {
		t.Errorf("mimetype not first = %q", got)
	}
}

func TestDetectNothing(t *testing.T) {
	cases := map[string][]byte{
		"empty":          nil,
		"one byte":       {0xFF},
		"text":           []byte("just some words\n"),
		"json":           []byte(`{"a":1}`),
		"xml not svg":    []byte(`<?xml version="1.0"?><root/>`),
		"svgx":           []byte("<svgx/>"),
		"svg later":      []byte("<g><svg/></g>"),
		"open comment":   []byte("<?xml never closed <svg/>"),
		"binary":         {0x01, 0x02, 0x03, 0x04, 0x05},
		"short ftyp":     []byte("\x00\x00\x00\x10ftyp"),
		"ftyp tiny size": append([]byte("\x00\x00\x00\x08ftypisom"), pad(nil, 16)...),
	}
	for n, b := range cases {
		if got := Detect(b); got != "" {
			t.Errorf("%s: Detect = %q, want empty", n, got)
		}
	}
}

func TestMP3Strict(t *testing.T) {
	bad := [][]byte{
		{0xFF, 0xFB, 0xF0, 0x00},             // bitrate index 15
		{0xFF, 0xFB, 0x00, 0x00},             // free format
		{0xFF, 0xFB, 0x9C, 0x00},             // sample rate index 3
		{0xFF, 0xE9, 0x90, 0x00},             // reserved version
		{0xFF, 0xF9, 0x90, 0x00},             // layer 0 (ADTS-like)
		{0xFF, 0xF1, 0x50, 0x80},             // AAC ADTS
		append(mp3(1)[:417:417], 0, 0, 0, 0), // second frame invalid
	}
	for i, b := range bad {
		if got := Detect(pad(b, 500)); got == "audio/mpeg" {
			t.Errorf("case %d read as mp3", i)
		}
	}
	rng := rand.New(rand.NewSource(1))
	hits := 0
	for i := 0; i < 20000; i++ {
		b := make([]byte, HeadSize)
		rng.Read(b)
		if Detect(b) == "audio/mpeg" {
			hits++
		}
		b[0], b[1] = 0xFF, 0xFB
		if Detect(b) == "audio/mpeg" {
			hits++
		}
	}
	if hits != 0 {
		t.Errorf("%d random buffers read as mp3", hits)
	}
}

func TestNormalize(t *testing.T) {
	long := "image/" + strings.Repeat("a", 10000)
	cases := []struct{ in, want string }{
		{"image/png", "image/png"},
		{"  IMAGE/PNG ; charset=x ", "image/png"},
		{"image/jpg", "image/jpeg"},
		{"image/JPG", "image/jpeg"},
		{"audio/mp3", "audio/mpeg"},
		{"audio/wave", "audio/wav"},
		{"video/x-m4v", "video/mp4"},
		{"application/javascript", "text/javascript"},
		{"application/x-gzip", "application/gzip"},
		{"image/svg", "image/svg+xml"},
		{"image/mp4", "image/mp4"},
		{"text/hmml", "text/hmml"},
		{"mov/mp4", ""},
		{".png", ""},
		{"png", ""},
		{"image/*", ""},
		{"*/*", ""},
		{"image/", ""},
		{"/png", ""},
		{"", ""},
		{"   ", ""},
		{"image/png\n", ""},
		{"image/pn\x00g", ""},
		{"image/png\x07", ""},
		{"image/p ng", ""},
		{"image/-png", ""},
		{"image/png/x", ""},
		{"ima ge/png", ""},
		{long, ""},
		{strings.Repeat("a", 10000), ""},
	}
	for _, c := range cases {
		if got := Normalize(c.in); got != c.want {
			t.Errorf("Normalize(%.40q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestExtRoundTrip(t *testing.T) {
	if len(extTable) < 40 {
		t.Fatalf("table has %d entries", len(extTable))
	}
	for typ, ext := range extTable {
		got, ok := Ext(typ)
		if !ok || got != ext || !strings.HasPrefix(ext, ".") || ext != strings.ToLower(ext) {
			t.Errorf("Ext(%q) = %q, %v", typ, got, ok)
		}
		if n := Normalize(typ); n != typ {
			t.Errorf("Normalize(%q) = %q", typ, n)
		}
	}
	for _, typ := range []string{"", "video/avi", "image/mp4", "text/hmml", "application/xhtml+xml", "IMAGE/PNG"} {
		if e, ok := Ext(typ); ok || e != "" {
			t.Errorf("Ext(%q) = %q, %v", typ, e, ok)
		}
	}
	// Every alias must land on a type that is not itself an alias.
	for from, to := range aliases {
		if _, ok := aliases[to]; ok {
			t.Errorf("alias %q chains through %q", from, to)
		}
	}
	// Every signature maps to an extension in the table by Decide.
	for _, c := range signatures {
		r := Decide(c.head, "")
		if r.Basis != BasisContent || r.Type != c.want {
			t.Errorf("%s: Decide = %+v", c.name, r)
		}
	}
}

func TestDecide(t *testing.T) {
	png := signatures[0].head
	cases := []struct {
		name     string
		head     []byte
		declared string
		want     Result
	}{
		{"content agrees", png, "image/png", Result{Type: "image/png", Ext: ".png", Basis: BasisContent, Declared: "image/png"}},
		{"content, no declared", png, "", Result{Type: "image/png", Ext: ".png", Basis: BasisContent}},
		{"content differs", png, "image/jpeg", Result{Type: "image/png", Ext: ".png", Basis: BasisContent, Declared: "image/jpeg", Differs: true}},
		{"declared junk", png, "mov/mp4", Result{Type: "image/png", Ext: ".png", Basis: BasisContent}},
		{"declared alias", signatures[1].head, "image/jpg", Result{Type: "image/jpeg", Ext: ".jpg", Basis: BasisContent, Declared: "image/jpeg"}},
		{"mp4 declared audio/mp4", ftyp("isom"), "audio/mp4", Result{Type: "video/mp4", Ext: ".mp4", Basis: BasisContent, Declared: "audio/mp4"}},
		{"mp4 declared x-m4v", ftyp("isom"), "video/x-m4v", Result{Type: "video/mp4", Ext: ".mp4", Basis: BasisContent, Declared: "video/mp4"}},
		{"mp4 declared quicktime", ftyp("isom"), "video/quicktime", Result{Type: "video/mp4", Ext: ".mp4", Basis: BasisContent, Declared: "video/quicktime", Differs: true}},
		{"mp4 declared image/mp4", ftyp("isom"), "image/mp4", Result{Type: "video/mp4", Ext: ".mp4", Basis: BasisContent, Declared: "image/mp4", Differs: true}},
		{"epub declared zip", epub(t, "application/epub+zip", true), "application/zip", Result{Type: "application/epub+zip", Ext: ".epub", Basis: BasisContent, Declared: "application/zip"}},
		{"html declared plain", []byte("<!DOCTYPE html><p>x"), "text/plain", Result{Type: "text/html", Ext: ".html", Basis: BasisContent, Declared: "text/plain", Differs: true, Script: true}},
		{"svg content", []byte("<svg/>"), "image/png", Result{Type: "image/svg+xml", Ext: ".svg", Basis: BasisContent, Declared: "image/png", Differs: true, Script: true}},
		{"png declared svg", png, "image/svg+xml", Result{Type: "image/png", Ext: ".png", Basis: BasisContent, Declared: "image/svg+xml", Differs: true, Script: true}},
		{"png declared html", png, "text/html; charset=utf-8", Result{Type: "image/png", Ext: ".png", Basis: BasisContent, Declared: "text/html", Differs: true, Script: true}},
		{"png declared xhtml", png, "application/xhtml+xml", Result{Type: "image/png", Ext: ".png", Basis: BasisContent, Declared: "application/xhtml+xml", Differs: true, Script: true}},

		{"json declared", []byte(`{"a":1}`), "application/json", Result{Type: "application/json", Ext: ".json", Basis: BasisDeclared, Declared: "application/json"}},
		{"json via alias", []byte(`{"a":1}`), "text/json", Result{Type: "application/json", Ext: ".json", Basis: BasisDeclared, Declared: "application/json"}},
		{"xml declared", []byte(`<?xml version="1.0"?><a/>`), "text/xml", Result{Type: "application/xml", Ext: ".xml", Basis: BasisDeclared, Declared: "application/xml", Script: true}},
		{"css declared", []byte("a{color:red}"), "text/css", Result{Type: "text/css", Ext: ".css", Basis: BasisDeclared, Declared: "text/css"}},
		{"csv declared", []byte("a,b\n1,2\n"), "text/csv", Result{Type: "text/csv", Ext: ".csv", Basis: BasisDeclared, Declared: "text/csv"}},
		{"markdown declared", []byte("# t\n"), "text/markdown", Result{Type: "text/markdown", Ext: ".md", Basis: BasisDeclared, Declared: "text/markdown"}},
		{"js declared", []byte("let a = 1;"), "application/javascript", Result{Type: "text/javascript", Ext: ".js.txt", Basis: BasisDeclared, Declared: "text/javascript", Script: true}},
		{"gltf declared", []byte(`{"asset":{"version":"2.0"}}`), "model/gltf+json", Result{Type: "model/gltf+json", Ext: ".gltf", Basis: BasisDeclared, Declared: "model/gltf+json"}},
		{"svg declared, not found", []byte("<g></g>"), "image/svg+xml", Result{Type: "image/svg+xml", Ext: ".svg", Basis: BasisDeclared, Declared: "image/svg+xml", Script: true}},
		{"empty declared plain", nil, "text/plain", Result{Type: "text/plain", Ext: ".txt", Basis: BasisDeclared, Declared: "text/plain"}},
		{"binary declared plain", []byte{1, 2, 3, 4}, "text/plain", Result{Ext: ".bin", Basis: BasisNone, Declared: "text/plain"}},
		{"binary declared html", []byte{1, 2, 3, 4}, "text/html", Result{Ext: ".bin", Basis: BasisNone, Declared: "text/html", Script: true}},

		{"contradicted png", []byte{1, 2, 3, 4}, "image/png", Result{Ext: ".bin", Basis: BasisNone, Declared: "image/png", Contradicted: true}},
		{"contradicted mp4", []byte("hello world"), "video/mp4", Result{Type: "text/plain", Ext: ".txt", Basis: BasisContent, Declared: "video/mp4", Contradicted: true, Differs: true}},
		{"contradicted pdf empty", nil, "application/pdf", Result{Ext: ".bin", Basis: BasisNone, Declared: "application/pdf", Contradicted: true}},
		{"contradicted glb", []byte("{}"), "model/gltf-binary", Result{Type: "text/plain", Ext: ".txt", Basis: BasisContent, Declared: "model/gltf-binary", Contradicted: true, Differs: true}},

		{"text fallback", []byte("hello\tworld\r\n"), "", Result{Type: "text/plain", Ext: ".txt", Basis: BasisContent}},
		{"text fallback utf8", []byte("héllo 世界"), "application/octet-stream", Result{Type: "text/plain", Ext: ".txt", Basis: BasisContent, Declared: "application/octet-stream", Differs: true}},
		{"text cut mid rune", []byte("héllo \xe4\xb8"), "", Result{Type: "text/plain", Ext: ".txt", Basis: BasisContent}},
		{"text declared unknown", []byte("hello"), "text/hmml", Result{Type: "text/plain", Ext: ".txt", Basis: BasisContent, Declared: "text/hmml", Differs: true}},
		{"control byte", []byte("hel\x00lo"), "", Result{Ext: ".bin", Basis: BasisNone}},
		{"invalid utf8", []byte("ab\xff\xfecd"), "", Result{Ext: ".bin", Basis: BasisNone}},
		{"empty", nil, "", Result{Ext: ".bin", Basis: BasisNone}},
		{"one byte", []byte{0x89}, "", Result{Ext: ".bin", Basis: BasisNone}},
		{"known signature, no ext", []byte("RIFF\x24\x00\x00\x00AVI LIST"), "text/plain", Result{Ext: ".bin", Basis: BasisNone, Declared: "text/plain"}},
		{"declared 10000 chars", png, "image/" + strings.Repeat("p", 10000), Result{Type: "image/png", Ext: ".png", Basis: BasisContent}},
		{"declared control chars", png, "image/p\x00ng\r\n", Result{Type: "image/png", Ext: ".png", Basis: BasisContent}},
		{"declared ext text", []byte("x"), ".png", Result{Type: "text/plain", Ext: ".txt", Basis: BasisContent}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Decide(c.head, c.declared); got != c.want {
				t.Errorf("got  %+v\nwant %+v", got, c.want)
			}
		})
	}
}

func TestDecideLongHead(t *testing.T) {
	b := append(append([]byte{}, signatures[0].head...), make([]byte, 100000)...)
	if r := Decide(b, ""); r.Type != "image/png" {
		t.Errorf("got %+v", r)
	}
	// A control byte past HeadSize does not matter.
	txt := append(bytes.Repeat([]byte("a"), HeadSize), 0)
	if r := Decide(txt, ""); r.Type != "text/plain" {
		t.Errorf("got %+v", r)
	}
}

func TestDecideRandomNoPanic(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	for i := 0; i < 2000; i++ {
		b := make([]byte, rng.Intn(64))
		rng.Read(b)
		r := Decide(b, "")
		if r.Basis == BasisNone && r.Ext != ".bin" {
			t.Fatalf("%x: %+v", b, r)
		}
		if r.Basis != BasisNone {
			if e, ok := Ext(r.Type); !ok || e != r.Ext {
				t.Fatalf("%x: %+v", b, r)
			}
		}
	}
}

func TestEPUBHeaderPastTheHeadDoesNotPanic(t *testing.T) {
	// A zip entry named mimetype whose extra-field length runs past the head.
	b := []byte("PK\x03\x04\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x08\x00\xff\xffmimetype")
	if got := Decide(b, "").Type; got != "application/zip" {
		t.Fatalf("type %q, want application/zip", got)
	}
}

func TestJavaScriptIsNeverAJSFile(t *testing.T) {
	js := []byte("var sh = new ActiveXObject(\"WScript.Shell\");\n")
	for _, decl := range []string{"application/javascript", "text/javascript", "application/x-javascript"} {
		d := Decide(js, decl)
		if d.Ext == ".js" || !d.Script {
			t.Errorf("declared %q: ext %q script %v, want no .js and marked", decl, d.Ext, d.Script)
		}
	}
	xml := []byte(`<?xml version="1.0"?><html xmlns="http://www.w3.org/1999/xhtml"><script>alert(1)</script></html>`)
	if d := Decide(xml, "application/xml"); !d.Script {
		t.Errorf("XHTML in XML not marked as able to run script: %+v", d)
	}
}

func TestTextWithAWeakSignatureStaysText(t *testing.T) {
	for _, s := range []string{"BMX bikes and riders\n", "ID3 tags explained\n", "OTTO the dog\n", "wOFF\n", "ttcf is a font collection\n"} {
		d := Decide([]byte(s), "text/plain")
		if d.Type != "text/plain" || d.Ext != ".txt" {
			t.Errorf("%q declared text/plain: %s %s", s, d.Type, d.Ext)
		}
	}
	bmp := append([]byte("BM"), make([]byte, 60)...)
	if d := Decide(bmp, ""); d.Ext != ".bmp" {
		t.Errorf("a real BMP header: %s", d.Ext)
	}
}

func TestIsXHTML(t *testing.T) {
	cases := map[string]bool{
		"<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE html PUBLIC \"-//W3C//DTD XHTML 1.0 Strict//EN\" \"http://www.w3.org/TR/xhtml1/DTD/xhtml1-strict.dtd\">\n<html xmlns=\"http://www.w3.org/1999/xhtml\"><body/></html>": true,
		"\xEF\xBB\xBF<?xml version=\"1.0\"?><!-- made by hand --><html xmlns=\"http://www.w3.org/1999/xhtml\"/>":                                                                                                                     true,
		"<?xml version=\"1.0\"?><svg xmlns=\"http://www.w3.org/2000/svg\"/>":                                                                                                                                                         false,
		"<?xml version=\"1.0\"?><root><html/></root>": false,
		"<?xml version=\"1.0\"?><htmlish/>":           false,
		"<!DOCTYPE html><html><body></body></html>":   false, // HTML, which Detect names
	}
	for in, want := range cases {
		if got := IsXHTML([]byte(in)); got != want {
			t.Errorf("IsXHTML(%q) = %v, want %v", in, got, want)
		}
	}
}
