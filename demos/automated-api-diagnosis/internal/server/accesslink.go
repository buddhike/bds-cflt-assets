package server

// The verifier of Launchpad's signed access links, and the session cookie that follows.
// The format is in demos/launchpad/docs/specs/001_design.md ("Access links"). Each demo
// carries its own copy of this file, because the demos share no Go library, and the golden
// vector in accesslink_test.go keeps the copies and Launchpad's signer in step.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
)

const (
	linkVersion = "v1"
	// maxLinkBytes bounds the whole token before anything is decoded.
	maxLinkBytes = 512
	// maxLinkLife is how far ahead an expiry may be: the 24 hours Launchpad signs, and 5
	// minutes of clock skew. A link cannot outlive it even if a signature is made for later.
	maxLinkLife = 24*time.Hour + 5*time.Minute
	// maxLinkSeconds is maxLinkLife as the integer it is compared with, so a huge exp cannot
	// overflow a Duration.
	maxLinkSeconds = int64(maxLinkLife / time.Second)
)

var errBadLink = errors.New("not a valid access link")

// ParseAccessPublicKey reads the key Launchpad passes: the standard base64, with padding, of
// a DER SubjectPublicKeyInfo. It must be an ECDSA key on P-256.
func ParseAccessPublicKey(b64 string) (*ecdsa.PublicKey, error) {
	der, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, errors.New("it is not base64")
	}
	pub, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, errors.New("it is not a DER public key")
	}
	key, ok := pub.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("it is not an ECDSA P-256 key")
	}
	return key, nil
}

// validAudience reports whether s looks like <demo id>/<instance id>.
func validAudience(s string) bool {
	demo, instance, ok := strings.Cut(s, "/")
	return ok && demo != "" && instance != "" && !strings.Contains(instance, "/")
}

// linkVerifier accepts a signed link for one audience.
type linkVerifier struct {
	key *ecdsa.PublicKey
	aud string
	now func() time.Time
}

// verify checks a link in the order the spec gives, and returns its expiry (seconds since
// 1970). Every failure is the same error: the caller answers 401 and says no more.
func (v *linkVerifier) verify(token string) (int64, error) {
	// 1. At most 512 bytes, exactly three parts, the first v1. A newline is refused up front:
	// the base64 decoder would skip it, and a link has none.
	if len(token) > maxLinkBytes || strings.ContainsAny(token, "\r\n") {
		return 0, errBadLink
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != linkVersion {
		return 0, errBadLink
	}
	// 2. base64url without padding. Strict also refuses stray bits in the last character.
	enc := base64.RawURLEncoding.Strict()
	payload, err := enc.DecodeString(parts[1])
	if err != nil {
		return 0, errBadLink
	}
	sig, err := enc.DecodeString(parts[2])
	if err != nil {
		return 0, errBadLink
	}
	// 3. The signature covers the payload bytes as they were sent. They are never re-encoded.
	digest := sha256.Sum256(payload)
	if !ecdsa.VerifyASN1(v.key, digest[:], sig) {
		return 0, errBadLink
	}
	// 4. Only a signed payload is parsed. aud is a string and exp an integer.
	var p struct {
		Aud json.RawMessage `json:"aud"`
		Exp json.RawMessage `json:"exp"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return 0, errBadLink
	}
	var aud string
	if err := json.Unmarshal(p.Aud, &aud); err != nil {
		return 0, errBadLink
	}
	exp, err := strconv.ParseInt(string(p.Exp), 10, 64) // "1.5", "1e9" and a quoted number all fail here
	if err != nil {
		return 0, errBadLink
	}
	// 5 to 7. The audience is this demo, the link has not expired, and it is not too far out.
	now := v.now().Unix()
	if !equal(aud, v.aud) || exp <= now || exp-now > maxLinkSeconds {
		return 0, errBadLink
	}
	return exp, nil
}

// sessionMAC is the lower-case hex of HMAC-SHA256(key = the access token, "session:" + exp).
func sessionMAC(accessToken, exp string) string {
	m := hmac.New(sha256.New, []byte(accessToken))
	m.Write([]byte("session:" + exp))
	return hex.EncodeToString(m.Sum(nil))
}

// signedCookieValue is what the session cookie holds in signed mode: <exp>.<mac>.
func signedCookieValue(accessToken string, exp int64) string {
	e := strconv.FormatInt(exp, 10)
	return e + "." + sessionMAC(accessToken, e)
}

// checkSignedCookie reports the expiry the cookie carries if it is genuine, has not run out and
// is not further ahead than a link could be. It is called on every request, so an expired session
// stops working at once.
//
// The cap matters: the MAC is made with the access token, so whoever knows the token can make a
// cookie for any exp. Without the cap a far-future one would be a session that never ends.
func checkSignedCookie(accessToken, value string, now time.Time) (int64, bool) {
	e, mac, ok := strings.Cut(value, ".")
	if !ok {
		return 0, false
	}
	exp, err := strconv.ParseInt(e, 10, 64)
	// The text must be the number's own form, so "+5" or "05" cannot stand for 5.
	if err != nil || strconv.FormatInt(exp, 10) != e {
		return 0, false
	}
	if !equal(mac, sessionMAC(accessToken, e)) || exp <= now.Unix() || exp-now.Unix() > maxLinkSeconds {
		return 0, false
	}
	return exp, true
}
