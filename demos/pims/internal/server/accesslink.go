package server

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

// Signed access links, as the Launchpad design defines them (demos/launchpad/docs/specs,
// "Access links"). Each demo carries its own copy of this file, because the demos share no
// Go library; the golden vector in accesslink_test.go keeps the copies in step.
//
// A link is "v1.<payload>.<signature>". The payload is JSON {"aud","exp"} and the signature is
// an ECDSA P-256 signature over SHA-256 of the payload's bytes exactly as sent, both
// base64url without padding.

const (
	linkVersion = "v1"
	// maxLinkLen bounds the token before anything is decoded.
	maxLinkLen = 512
	// maxLinkLifeSeconds is 24 hours and 5 minutes of clock skew: a link, and the cookie it earns,
	// cannot outlive that, even if a signature is made for a later time. It is compared in whole
	// seconds, so no exp can overflow it.
	maxLinkLifeSeconds = 24*60*60 + 5*60
)

// errLink is every reason a link is refused. The reason is deliberately not told to the
// caller: the answer is 401 either way.
var errLink = errors.New("the access link is not valid")

// LinkVerifier checks the signed links of one demo instance.
type LinkVerifier struct {
	pub *ecdsa.PublicKey
	aud string
}

// NewLinkVerifier reads the public key, the base64 of the DER SubjectPublicKeyInfo that
// kms:GetPublicKey returns, which must be an ECDSA P-256 key. aud is "<demo id>/<instance id>".
func NewLinkVerifier(publicKey, aud string) (*LinkVerifier, error) {
	if strings.TrimSpace(aud) == "" || !strings.Contains(aud, "/") {
		return nil, errors.New("the audience must be <demo id>/<instance id>")
	}
	der, err := base64.StdEncoding.DecodeString(strings.TrimSpace(publicKey))
	if err != nil {
		return nil, errors.New("the public key is not base64")
	}
	k, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, errors.New("the public key is not a DER SubjectPublicKeyInfo")
	}
	pub, ok := k.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, errors.New("the public key is not an ECDSA P-256 key")
	}
	return &LinkVerifier{pub: pub, aud: strings.TrimSpace(aud)}, nil
}

// Verify checks a link at time now and returns its expiry. The order is the design's:
// shape, strict decoding, the signature over the payload bytes as sent, and only then the
// payload itself (audience, expiry, and a lifetime within the cap).
func (v *LinkVerifier) Verify(token string, now time.Time) (exp time.Time, err error) {
	// Go's base64 decoder skips \r and \n, so a token with one in it would decode to the bytes of
	// the token without: a second spelling of one link. Refuse it before decoding anything.
	if len(token) > maxLinkLen || strings.ContainsAny(token, "\r\n") {
		return time.Time{}, errLink
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != linkVersion {
		return time.Time{}, errLink
	}
	// Strict: padding is refused, and so is an encoding with stray trailing bits, which would
	// give one payload more than one spelling.
	enc := base64.RawURLEncoding.Strict()
	payload, err := enc.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, errLink
	}
	sig, err := enc.DecodeString(parts[2])
	if err != nil {
		return time.Time{}, errLink
	}
	digest := sha256.Sum256(payload)
	if !ecdsa.VerifyASN1(v.pub, digest[:], sig) {
		return time.Time{}, errLink
	}

	var fields map[string]json.RawMessage
	if json.Unmarshal(payload, &fields) != nil {
		return time.Time{}, errLink
	}
	var aud string
	var expSec int64
	if json.Unmarshal(fields["aud"], &aud) != nil || json.Unmarshal(fields["exp"], &expSec) != nil {
		return time.Time{}, errLink // aud must be a string and exp an integer
	}
	if aud != v.aud {
		return time.Time{}, errLink
	}
	if !withinLife(expSec, now) {
		return time.Time{}, errLink
	}
	return time.Unix(expSec, 0), nil
}

// withinLife reports whether an expiry is in the future and no more than the cap away. It is
// whole seconds throughout: once exp is known to be after now, the difference cannot overflow.
func withinLife(expSec int64, now time.Time) bool {
	return expSec > now.Unix() && expSec-now.Unix() <= maxLinkLifeSeconds
}

// sessionMAC is the proof half of the signed-mode cookie: the lower-case hex of
// HMAC-SHA256 keyed with the access token over "session:<exp>". The token is in no URL.
func sessionMAC(accessToken, exp string) string {
	h := hmac.New(sha256.New, []byte(accessToken))
	h.Write([]byte("session:" + exp))
	return hex.EncodeToString(h.Sum(nil))
}

// sessionCookie is the cookie value for a link that expires at exp: "<exp>.<mac>".
func sessionCookie(accessToken string, exp time.Time) string {
	e := strconv.FormatInt(exp.Unix(), 10)
	return e + "." + sessionMAC(accessToken, e)
}

// checkSessionCookie accepts a signed-mode cookie whose expiry has not passed, is no further
// away than a link may be, and whose MAC is right, comparing the MAC in constant time. The
// cap matters: whoever holds the access token (an old legacy link) can compute the MAC for any
// exp, so the exp is bounded here too. It returns the expiry, which the gate enforces on every
// request and a stream must end at.
func checkSessionCookie(accessToken, value string, now time.Time) (time.Time, bool) {
	e, mac, ok := strings.Cut(value, ".")
	if !ok {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(e, 10, 64)
	if err != nil || sec <= 0 || strconv.FormatInt(sec, 10) != e {
		return time.Time{}, false
	}
	if !hmac.Equal([]byte(mac), []byte(sessionMAC(accessToken, e))) {
		return time.Time{}, false
	}
	if !withinLife(sec, now) {
		return time.Time{}, false
	}
	return time.Unix(sec, 0), true
}
