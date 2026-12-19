// Package mediatype decides what type a downloaded file is and which
// extension it is written with. The file's own leading bytes decide the type.
// The media type declared in token metadata is hostile input and only a hint.
// Extensions come from a fixed table in this package, never from metadata
// text or the operating system's tables.
package mediatype

import (
	"bytes"
	"net/http"
	"strings"
	"unicode/utf8"
)

// HeadSize is how many leading bytes callers should pass.
const HeadSize = 4096

// maxDeclared caps the length of a declared type that Normalize looks at.
const maxDeclared = 256

// Basis says what named the file.
type Basis string

const (
	// BasisContent: the bytes identified the type.
	BasisContent Basis = "content"
	// BasisDeclared: the bytes identify nothing because the format has no
	// signature, and the declared type names the file.
	BasisDeclared Basis = "declared"
	// BasisNone: nothing named the file.
	BasisNone Basis = "none"
)

// Result is the outcome of Decide.
type Result struct {
	Type, Ext string
	Basis     Basis
	// Declared is the normalized declared type, "" if unusable.
	Declared string
	// Differs: the content type differs from the declared one.
	Differs bool
	// Contradicted: the declared type has a signature the bytes lack.
	Contradicted bool
	// Script: the file can run script when opened in a browser.
	Script bool
}

// extTable is the fixed type to extension table. JavaScript is never .js:
// on Windows a double-clicked .js file runs in Windows Script Host with the
// user's rights.
var extTable = map[string]string{
	"image/png":                   ".png",
	"image/jpeg":                  ".jpg",
	"image/gif":                   ".gif",
	"image/webp":                  ".webp",
	"image/svg+xml":               ".svg",
	"image/avif":                  ".avif",
	"image/heic":                  ".heic",
	"image/bmp":                   ".bmp",
	"image/x-icon":                ".ico",
	"image/tiff":                  ".tiff",
	"video/mp4":                   ".mp4",
	"video/quicktime":             ".mov",
	"video/webm":                  ".webm",
	"audio/mpeg":                  ".mp3",
	"audio/wav":                   ".wav",
	"application/ogg":             ".ogg",
	"audio/ogg":                   ".ogg",
	"audio/flac":                  ".flac",
	"audio/mp4":                   ".m4a",
	"audio/aiff":                  ".aiff",
	"audio/midi":                  ".mid",
	"model/gltf-binary":           ".glb",
	"model/gltf+json":             ".gltf",
	"application/pdf":             ".pdf",
	"application/zip":             ".zip",
	"application/epub+zip":        ".epub",
	"application/gzip":            ".gz",
	"application/vnd.rar":         ".rar",
	"application/x-7z-compressed": ".7z",
	"text/html":                   ".html",
	"text/plain":                  ".txt",
	"application/json":            ".json",
	"text/css":                    ".css",
	"text/csv":                    ".csv",
	"text/markdown":               ".md",
	"application/xml":             ".xml",
	"text/javascript":             ".js.txt",
	"application/wasm":            ".wasm",
	"font/ttf":                    ".ttf",
	"font/otf":                    ".otf",
	"font/woff":                   ".woff",
	"font/woff2":                  ".woff2",
}

// Ext returns the extension, with its leading dot, for a canonical type.
// An unknown type has none.
func Ext(typ string) (string, bool) {
	e, ok := extTable[typ]
	return e, ok
}

// aliases maps known variants to the canonical type.
var aliases = map[string]string{
	"image/jpg":                    "image/jpeg",
	"image/pjpeg":                  "image/jpeg",
	"image/svg":                    "image/svg+xml",
	"image/x-png":                  "image/png",
	"image/x-ms-bmp":               "image/bmp",
	"image/x-bmp":                  "image/bmp",
	"image/ico":                    "image/x-icon",
	"image/vnd.microsoft.icon":     "image/x-icon",
	"image/heif":                   "image/heic",
	"image/heic-sequence":          "image/heic",
	"image/heif-sequence":          "image/heic",
	"image/tif":                    "image/tiff",
	"video/x-m4v":                  "video/mp4",
	"video/mov":                    "video/quicktime",
	"audio/mp3":                    "audio/mpeg",
	"audio/mpeg3":                  "audio/mpeg",
	"audio/x-mpeg":                 "audio/mpeg",
	"audio/x-mp3":                  "audio/mpeg",
	"audio/wave":                   "audio/wav",
	"audio/x-wav":                  "audio/wav",
	"audio/vnd.wave":               "audio/wav",
	"audio/x-aiff":                 "audio/aiff",
	"audio/x-flac":                 "audio/flac",
	"audio/m4a":                    "audio/mp4",
	"audio/x-m4a":                  "audio/mp4",
	"audio/mid":                    "audio/midi",
	"audio/x-midi":                 "audio/midi",
	"application/x-zip-compressed": "application/zip",
	"application/x-zip":            "application/zip",
	"application/x-gzip":           "application/gzip",
	"application/x-rar":            "application/vnd.rar",
	"application/x-rar-compressed": "application/vnd.rar",
	"application/x-javascript":     "text/javascript",
	"application/javascript":       "text/javascript",
	"application/ecmascript":       "text/javascript",
	"text/json":                    "application/json",
	"text/xml":                     "application/xml",
	"text/x-markdown":              "text/markdown",
	"application/x-font-ttf":       "font/ttf",
	"application/x-font-truetype":  "font/ttf",
	"application/x-font-otf":       "font/otf",
	"application/font-woff":        "font/woff",
	"application/x-font-woff":      "font/woff",
	"application/font-woff2":       "font/woff2",
	"application/x-7z":             "application/x-7z-compressed",
	"application/epub":             "application/epub+zip",
	"model/gltf":                   "model/gltf+json",
}

var topLevels = map[string]bool{
	"application": true, "audio": true, "font": true, "image": true,
	"message": true, "model": true, "multipart": true, "text": true,
	"video": true, "example": true,
}

func tokenChar(c byte, first bool) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		return true
	case first:
		return false
	}
	return strings.IndexByte("!#$&^_.+-", c) >= 0
}

// Normalize lowercases, trims spaces, drops parameters after ';' and maps
// known aliases to the canonical type. It returns "" for anything that is not
// a type/subtype token with a registered top-level type, so ".png",
// "image/*", "image/" and "mov/mp4" give "". A well-formed type that is not
// known, such as "image/mp4" or "text/hmml", is returned as is: it is not
// guessed into another type, and Decide never names a file from it.
func Normalize(declared string) string {
	if len(declared) > maxDeclared {
		return ""
	}
	s := declared
	if i := strings.IndexByte(s, ';'); i >= 0 {
		s = s[:i]
	}
	s = strings.ToLower(strings.Trim(s, " "))
	top, sub, ok := strings.Cut(s, "/")
	if !ok || !topLevels[top] || sub == "" {
		return ""
	}
	for i := 0; i < len(sub); i++ {
		if !tokenChar(sub[i], i == 0) {
			return ""
		}
	}
	if a, ok := aliases[s]; ok {
		return a
	}
	return s
}

// Detect returns the type identified from content, canonical, or "" when the
// bytes identify nothing specific. Plain text is not reported here; use
// IsText. Types Detect can name that have no extension (for example
// video/avi) are returned too.
func Detect(head []byte) string {
	if len(head) > HeadSize {
		head = head[:HeadSize]
	}
	if len(head) == 0 {
		return ""
	}
	switch {
	case bytes.HasPrefix(head, []byte("glTF")):
		return "model/gltf-binary"
	case bytes.HasPrefix(head, []byte("fLaC")):
		return "audio/flac"
	case bytes.HasPrefix(head, []byte{0x37, 0x7A, 0xBC, 0xAF, 0x27, 0x1C}):
		return "application/x-7z-compressed"
	case bytes.HasPrefix(head, []byte("II*\x00")), bytes.HasPrefix(head, []byte("MM\x00*")),
		bytes.HasPrefix(head, []byte("II+\x00")), bytes.HasPrefix(head, []byte("MM\x00+")):
		return "image/tiff"
	case bytes.HasPrefix(head, []byte("PK\x03\x04")):
		if isEPUB(head) {
			return "application/epub+zip"
		}
		return "application/zip"
	}
	if t := detectFtyp(head); t != "" {
		return t
	}
	if isSVG(head) {
		return "image/svg+xml"
	}
	if isMP3(head) {
		return "audio/mpeg"
	}
	t, _, _ := strings.Cut(http.DetectContentType(head), ";")
	t = strings.TrimSpace(t)
	switch t {
	case "text/plain", "application/octet-stream", "text/xml", "":
		return ""
	}
	if a, ok := aliases[t]; ok {
		return a
	}
	return t
}

// IsText reports whether head is text the way DetectContentType decides
// text/plain, but stricter: valid UTF-8 with no control bytes other than tab,
// CR and LF. A rune cut off at the end of head is tolerated. Empty is not text.
func IsText(head []byte) bool {
	if len(head) == 0 {
		return false
	}
	for i := 0; i < len(head); {
		r, n := utf8.DecodeRune(head[i:])
		if r == utf8.RuneError && n <= 1 {
			if !utf8.FullRune(head[i:]) {
				return true
			}
			return false
		}
		if (r < 0x20 && r != '\t' && r != '\r' && r != '\n') || r == 0x7f {
			return false
		}
		i += n
	}
	return true
}

func isEPUB(b []byte) bool {
	// Local file header: method at 8, name length at 26, extra length at 28.
	if len(b) < 30 || b[8] != 0 || b[9] != 0 {
		return false
	}
	n := int(b[26]) | int(b[27])<<8
	x := int(b[28]) | int(b[29])<<8
	if n != len("mimetype") || len(b) < 30+n || string(b[30:30+n]) != "mimetype" {
		return false
	}
	if 30+n+x > len(b) {
		return false
	}
	return bytes.HasPrefix(b[30+n+x:], []byte("application/epub+zip"))
}

var ftypBrands = map[string]string{
	"qt  ": "video/quicktime",
	"M4A ": "audio/mp4", "M4B ": "audio/mp4", "F4A ": "audio/mp4", "F4B ": "audio/mp4",
	"M4V ": "video/mp4", "M4VH": "video/mp4", "M4VP": "video/mp4",
	"heic": "image/heic", "heix": "image/heic", "mif1": "image/heic", "msf1": "image/heic",
	"avif": "image/avif", "avis": "image/avif",
	"isom": "video/mp4", "iso2": "video/mp4", "iso3": "video/mp4", "iso4": "video/mp4",
	"iso5": "video/mp4", "iso6": "video/mp4", "iso7": "video/mp4", "iso8": "video/mp4",
	"iso9": "video/mp4", "mp41": "video/mp4", "mp42": "video/mp4", "avc1": "video/mp4",
	"dash": "video/mp4", "mmp4": "video/mp4", "MSNV": "video/mp4", "f4v ": "video/mp4",
	"f4p ": "video/mp4",
}

// detectFtyp reads the ISO-BMFF ftyp box: size, "ftyp", major brand, minor
// version, then compatible brands up to the box's end. A generic heif major
// brand (mif1, msf1) with an avif compatible brand is avif. A major brand
// that is not in the table falls back to the first known compatible brand.
func detectFtyp(b []byte) string {
	if len(b) < 16 || string(b[4:8]) != "ftyp" {
		return ""
	}
	size := int(uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3]))
	if size < 16 {
		return ""
	}
	end := min(size, len(b))
	var compat []string
	for i := 16; i+4 <= end; i += 4 {
		compat = append(compat, string(b[i:i+4]))
	}
	major := string(b[8:12])
	t, ok := ftypBrands[major]
	if ok && (major == "mif1" || major == "msf1") {
		for _, c := range compat {
			if c == "avif" || c == "avis" {
				return "image/avif"
			}
		}
	}
	if ok {
		return t
	}
	for _, c := range compat {
		if t, ok := ftypBrands[c]; ok {
			return t
		}
	}
	return ""
}

// isSVG reports whether the first element is <svg, after an optional BOM,
// whitespace, XML declaration or processing instructions, comments and a
// DOCTYPE.
func isSVG(b []byte) bool { return rootIs(b, "svg") }

// IsXHTML reports whether head begins with an XML declaration and its
// first element is <html: an XHTML document, which Detect leaves unnamed
// because it begins like any XML. A browser renders it as a web page.
func IsXHTML(head []byte) bool {
	if len(head) > HeadSize {
		head = head[:HeadSize]
	}
	b := bytes.TrimLeft(bytes.TrimPrefix(head, []byte{0xEF, 0xBB, 0xBF}), " \t\r\n")
	return bytes.HasPrefix(b, []byte("<?xml")) && rootIs(head, "html")
}

// rootIs reports whether the first element is <name, after an optional
// BOM, whitespace, XML declaration or processing instructions, comments
// and a DOCTYPE.
func rootIs(b []byte, name string) bool {
	b = bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
	for {
		b = bytes.TrimLeft(b, " \t\r\n")
		switch {
		case bytes.HasPrefix(b, []byte("<?")):
			i := bytes.Index(b, []byte("?>"))
			if i < 0 {
				return false
			}
			b = b[i+2:]
		case bytes.HasPrefix(b, []byte("<!--")):
			i := bytes.Index(b[4:], []byte("-->"))
			if i < 0 {
				return false
			}
			b = b[4+i+3:]
		case len(b) >= 9 && strings.EqualFold(string(b[:9]), "<!doctype"):
			depth := 0
			var quote byte
			i := 9
			for ; i < len(b); i++ {
				c := b[i]
				if quote != 0 {
					if c == quote {
						quote = 0
					}
					continue
				}
				if c == '"' || c == '\'' {
					quote = c
				} else if c == '[' {
					depth++
				} else if c == ']' {
					depth--
				} else if c == '>' && depth <= 0 {
					break
				}
			}
			if i >= len(b) {
				return false
			}
			b = b[i+1:]
		case bytes.HasPrefix(b, []byte("<"+name)):
			if len(b) < len(name)+2 {
				return false
			}
			switch b[len(name)+1] {
			case ' ', '\t', '\r', '\n', '>', '/':
				return true
			}
			return false
		default:
			return false
		}
	}
}

var (
	mpegBitrates = map[[2]int][15]int{
		{1, 1}: {0, 32, 64, 96, 128, 160, 192, 224, 256, 288, 320, 352, 384, 416, 448},
		{1, 2}: {0, 32, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384},
		{1, 3}: {0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320},
		{2, 1}: {0, 32, 48, 56, 64, 80, 96, 112, 128, 144, 160, 176, 192, 224, 256},
		{2, 2}: {0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160},
		{2, 3}: {0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160},
	}
	mpegRates = map[int][3]int{
		10: {44100, 48000, 32000}, // MPEG-1
		20: {22050, 24000, 16000}, // MPEG-2
		25: {11025, 12000, 8000},  // MPEG-2.5
	}
)

// mpegFrame parses an MPEG audio frame header and returns the frame length.
// Reserved version, layer, bitrate and sample-rate values and free-format
// streams are rejected.
func mpegFrame(b []byte) (int, bool) {
	if len(b) < 4 || b[0] != 0xFF || b[1]&0xE0 != 0xE0 {
		return 0, false
	}
	var ver, rateKey int
	switch (b[1] >> 3) & 3 {
	case 3:
		ver, rateKey = 1, 10
	case 2:
		ver, rateKey = 2, 20
	case 0:
		ver, rateKey = 2, 25
	default:
		return 0, false
	}
	var layer int
	switch (b[1] >> 1) & 3 {
	case 3:
		layer = 1
	case 2:
		layer = 2
	case 1:
		layer = 3
	default:
		return 0, false
	}
	bi := int(b[2] >> 4)
	if bi == 0 || bi == 15 {
		return 0, false
	}
	si := int(b[2]>>2) & 3
	if si == 3 {
		return 0, false
	}
	br := mpegBitrates[[2]int{ver, layer}][bi] * 1000
	sr := mpegRates[rateKey][si]
	pad := int(b[2]>>1) & 1
	switch {
	case layer == 1:
		return (12*br/sr + pad) * 4, true
	case layer == 3 && ver == 2:
		return 72*br/sr + pad, true
	}
	return 144*br/sr + pad, true
}

// isMP3 matches an MPEG audio frame at offset 0 (no ID3 tag). When the next
// frame lies inside head it must be valid too.
func isMP3(b []byte) bool {
	n, ok := mpegFrame(b)
	if !ok {
		return false
	}
	if n+4 <= len(b) {
		_, ok := mpegFrame(b[n:])
		// A stream keeps its version, layer and sample rate.
		return ok && b[n+1]&0x1E == b[1]&0x1E && b[n+2]&0x0C == b[2]&0x0C
	}
	return true
}

// noSignature lists table types whose formats have no signature, so only the
// declared type can name them. image/svg+xml is here for an SVG that Detect
// did not find.
var noSignature = map[string]bool{
	"text/plain": true, "application/json": true, "text/csv": true,
	"text/css": true, "text/markdown": true, "text/html": true,
	"application/xml": true, "text/javascript": true, "model/gltf+json": true,
	"image/svg+xml": true,
}

// scriptTypes can run script when opened: HTML, XHTML and SVG in a browser,
// XML that holds XHTML, and JavaScript (saved as .js.txt, still marked).
var scriptTypes = map[string]bool{
	"text/html": true, "application/xhtml+xml": true, "image/svg+xml": true,
	"application/xml": true, "text/javascript": true,
}

// weakSignatures are types whose signature is a few printable characters,
// which plain text can begin with ("BM", "ID3", "OTTO", "wOFF", "ttcf").
// Bytes that are text all through are read as text, not as one of these.
var weakSignatures = map[string]bool{
	"image/bmp": true, "audio/mpeg": true, "font/otf": true, "font/woff": true,
	"font/collection": true, "font/ttf": true,
}

// same reports whether two canonical types count as one for Differs: equal,
// or close relatives (mp4 video and audio, the ogg types, epub and zip).
func same(a, b string) bool {
	if a == b {
		return true
	}
	groups := [][]string{
		{"video/mp4", "audio/mp4"},
		{"application/ogg", "audio/ogg", "video/ogg"},
		{"application/zip", "application/epub+zip"},
	}
	for _, g := range groups {
		var ia, ib bool
		for _, t := range g {
			ia = ia || t == a
			ib = ib || t == b
		}
		if ia && ib {
			return true
		}
	}
	return false
}

// Decide names a file from its leading bytes and a declared type.
//
//  1. A type Detect names that is in the table names the file (BasisContent).
//     Differs is set when a declared type is present and not the same type.
//  2. A type Detect names that has no extension (video/avi) leaves the file
//     unnamed: neither the declared type nor text fallback applies.
//  3. When the bytes identify nothing, a declared type that has no signature
//     names the file (BasisDeclared) if the bytes are text or empty. A
//     declared type that has a signature is Contradicted and not used.
//  4. Text bytes give text/plain; anything else gives Type "" and ".bin".
//
// Script is set when the final or the declared type is in scriptTypes.
// Text that begins with a weak signature is read as text (weakSignatures).
func Decide(head []byte, declared string) Result {
	if len(head) > HeadSize {
		head = head[:HeadSize]
	}
	d := Normalize(declared)
	r := Result{Ext: ".bin", Basis: BasisNone, Declared: d, Script: scriptTypes[d]}
	text := IsText(head)
	if det := Detect(head); det != "" && !(text && weakSignatures[det]) {
		if ext, ok := Ext(det); ok {
			r.Type, r.Ext, r.Basis = det, ext, BasisContent
			r.Differs = d != "" && !same(det, d)
			r.Script = r.Script || scriptTypes[det]
		}
		return r
	}
	if ext, ok := Ext(d); ok {
		switch {
		case !noSignature[d]:
			r.Contradicted = true
		case text || len(head) == 0:
			r.Type, r.Ext, r.Basis = d, ext, BasisDeclared
			return r
		}
	}
	if text {
		r.Type, r.Ext, r.Basis = "text/plain", ".txt", BasisContent
		r.Differs = d != "" && d != "text/plain"
	}
	return r
}
