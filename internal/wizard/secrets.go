package wizard

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/crypto2099/repinit/internal/blockfrost"
	"github.com/crypto2099/repinit/internal/pinata"
)

// secretKind names one of the secrets this program asks for, by the shape
// a pasted value of it has.
type secretKind int

const (
	notASecret secretKind = iota
	secretBlockfrost
	secretFilebase
	// secretPinata is a JWT pasted on its own.
	secretPinata
	// secretPinataInText is a JWT inside other text, such as
	// "Bearer <jwt>".
	secretPinataInText
	// secretPinataKey and secretPinataSecret are the API key (20 hex
	// characters) and API secret (64) Pinata shows beside the JWT.
	secretPinataKey
	secretPinataSecret
)

func (k secretKind) name() string {
	switch k {
	case secretBlockfrost:
		return "Blockfrost project ID"
	case secretFilebase:
		return "Filebase token"
	case secretPinata, secretPinataInText:
		return "Pinata JWT"
	case secretPinataKey:
		return "Pinata API key"
	case secretPinataSecret:
		return "Pinata API secret"
	}
	return ""
}

// secretShape reports which of the program's secrets s is shaped like, if
// any: a Blockfrost project ID (any network), a Filebase token, a JWT such
// as Pinata shows for a key, on its own or inside other text, or the API
// key or secret Pinata shows beside it, alone, labelled as Pinata's
// copy-all button labels it, or as the host of an address. Quotes and
// spaces around s are ignored, as the folder prompt ignores them, except
// that a JWT in quotes counts as one inside other text.
func secretShape(s string) secretKind {
	t := strings.TrimSpace(s)
	s = strings.TrimSpace(strings.Trim(t, `"'`))
	switch {
	case s == "":
		return notASecret
	case blockfrost.LooksLikeProjectID(s):
		return secretBlockfrost
	case looksLikeFilebaseToken(s):
		return secretFilebase
	case looksLikeJWT(t):
		return secretPinata
	case jwtInText.MatchString(t), jwtPiece.MatchString(t):
		return secretPinataInText
	}
	return pinataHexShape(s)
}

// jwtInText finds a JWT anywhere in a paste: three base64url parts joined
// by dots, the first two beginning "eyJ" as a JSON object's base64 does.
var jwtInText = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{4,}\.eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{8,}`)

// jwtPiece finds a part of a JWT that arrived apart from the rest, such as
// a payload after a line break: base64url of a JSON object long enough to
// carry anything.
var jwtPiece = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{16,}`)

// pinataHexShape reports whether s is the API key or secret Pinata shows
// beside the JWT: alone, after an API Key or API Secret label, as the host
// of an address such as key:5001, or several of them separated by spaces.
func pinataHexShape(s string) secretKind {
	if k := bareHexKind(s); k != notASecret {
		return k
	}
	if label, rest, ok := pinataLabel(s); ok && label != "jwt" {
		return bareHexKind(rest)
	}
	host := strings.TrimSuffix(s, "/")
	for _, scheme := range []string{"http://", "https://"} {
		if len(host) > len(scheme) && strings.EqualFold(host[:len(scheme)], scheme) {
			host = host[len(scheme):]
		}
	}
	if h, port, ok := strings.Cut(host, ":"); ok && port != "" && strings.Trim(port, "0123456789") == "" {
		if k := bareHexKind(h); k != notASecret {
			return k
		}
	}
	if fields := strings.Fields(s); len(fields) > 1 {
		kind := secretPinataKey
		for _, f := range fields {
			switch bareHexKind(f) {
			case notASecret:
				return notASecret
			case secretPinataSecret:
				kind = secretPinataSecret
			}
		}
		return kind
	}
	return notASecret
}

// bareHexKind reports whether s, quotes, spaces and a 0x aside, is the
// API key (20 hex characters) or API secret (64) Pinata shows, in either
// case, with at least one letter and one digit. A run of digits alone,
// such as a date and time used as a folder name, is not taken for one.
func bareHexKind(s string) secretKind {
	s = strings.TrimSpace(strings.Trim(strings.TrimSpace(s), `"'`))
	if len(s) > 2 && (s[:2] == "0x" || s[:2] == "0X") {
		s = s[2:]
	}
	if len(s) != 20 && len(s) != 64 {
		return notASecret
	}
	letter, digit := false, false
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			digit = true
		case r >= 'a' && r <= 'f', r >= 'A' && r <= 'F':
			letter = true
		default:
			return notASecret
		}
	}
	switch {
	case !letter || !digit:
		return notASecret
	case len(s) == 20:
		return secretPinataKey
	}
	return secretPinataSecret
}

// pinataLabel splits a line labelled as Pinata's copy-all button labels
// the three values of a key ("API Key: ...", "API Secret: ...", "JWT:
// ..."), giving the label in lower case ("api key", "api secret" or "jwt")
// and what follows it.
func pinataLabel(s string) (label, rest string, ok bool) {
	m := labelled.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return "", "", false
	}
	return strings.ToLower(strings.Join(strings.Fields(m[1]), " ")), strings.TrimSpace(m[2]), true
}

var labelled = regexp.MustCompile(`(?i)^(api\s*key|api\s*secret|jwt)\s*[:=]\s*(.*)$`)

// existingHexFolder reports whether dir, which has the shape of a Pinata
// API key or secret and nothing else, names a folder that already exists:
// such a name can be a real folder, so it is used as one.
func existingHexFolder(dir string) bool {
	if bareHexKind(dir) == notASecret {
		return false
	}
	abs, err := filepath.Abs(expandHome(strings.Trim(strings.TrimSpace(dir), `"'`)))
	if err != nil {
		return false
	}
	fi, err := os.Stat(abs)
	return err == nil && fi.IsDir()
}

// looksLikeFilebaseToken reports whether s has the shape of a Filebase
// bucket token: base64 of three parts separated by colons, an access key,
// a secret and a bucket name.
func looksLikeFilebaseToken(s string) bool {
	if len(s) < 24 || len(s) > 512 {
		return false
	}
	var raw []byte
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil {
			raw = b
			break
		}
	}
	if raw == nil {
		return false
	}
	parts := strings.Split(string(raw), ":")
	if len(parts) != 3 {
		return false
	}
	return filebaseKeyPart.MatchString(parts[0]) && filebaseKeyPart.MatchString(parts[1]) && bucketName.MatchString(parts[2])
}

var (
	filebaseKeyPart = regexp.MustCompile(`^[A-Za-z0-9+/=_-]{8,128}$`)
	bucketName      = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
)

// looksLikeJWT is pinata.LooksLikeJWT made strict enough to tell a JWT from
// a host name with three labels: the header and the payload are JSON
// objects, so their base64 begins "eyJ".
func looksLikeJWT(s string) bool {
	if !pinata.LooksLikeJWT(s) {
		return false
	}
	parts := strings.Split(s, ".")
	return strings.HasPrefix(parts[0], "eyJ") && strings.HasPrefix(parts[1], "eyJ")
}

// refuseSecret reports whether s is shaped like one of the program's
// secrets other than those in allow. If it is, it says so without showing
// s, and the caller neither shows, sends, looks up nor logs it. here names
// what belongs at the prompt, such as "a node address", and then says how
// to get it.
func refuseSecret(u *UI, s string, here, then string, allow ...secretKind) bool {
	k := secretShape(s)
	if k == notASecret || slices.Contains(allow, k) {
		return false
	}
	u.Say("That looks like your %s, not %s, so it was", k.name(), here)
	u.Say("not sent anywhere. %s", then)
	return true
}
