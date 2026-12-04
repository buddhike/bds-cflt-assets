package server

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"
)

// The signed access link of Launchpad (demos/launchpad/docs/specs/001_design.md, "Access links").
// This is this demo's copy of the verifier: the demos share no Go library, and the golden vector
// in accesslink_test.go keeps every copy and Launchpad's signer in step.
//
//	https://<host>/?access=v1.<base64url payload>.<base64url signature>
//
// The payload is {"aud":"<demo id>/<instance id>","exp":<unix seconds>}. The signature is the ASN.1
// DER ECDSA signature of a P-256 key over SHA-256 of the payload bytes, as they were sent.

const (
	// linkVersion is the literal first part of a token.
	linkVersion = "v1"
	// maxLinkLen is the longest token the gate looks at.
	maxLinkLen = 512
	// maxLinkLife is how far ahead exp may be, in seconds: 24 hours, and 5 minutes of clock skew. It
	// is compared in whole seconds. As a time.Duration the distance to a far-off exp wraps (an exp
	// 18446744074 s ahead is 0.29 s once multiplied by a billion nanoseconds), and the cap would pass.
	maxLinkLife int64 = 86400 + 300
	// sessionPrefix keys the session cookie's MAC to its purpose.
	sessionPrefix = "session:"
)

// errLink is why a link or a cookie was refused. It is never shown to the browser (every refusal
// is the same 401) and never logged with the token.
var errLink = errors.New("not a valid access link")

// LinkVerifier checks the signed links and the session cookies they are exchanged for. A nil
// *LinkVerifier is the legacy mode, which the gate does not ask.
type LinkVerifier struct {
	pub *ecdsa.PublicKey
	aud string
}

// NewLinkVerifier reads the public key (the base64 of a DER SubjectPublicKeyInfo, as Launchpad
// passes it) and the audience this demo answers to. A key that does not parse, or is not a P-256
// ECDSA key, is an error: a demo given a key that it cannot use must not start, and never falls
// back to the legacy mode.
func NewLinkVerifier(publicKey, audience string) (*LinkVerifier, error) {
	if audience == "" {
		return nil, errors.New("no audience: the demo does not know its demo and instance id")
	}
	der, err := base64.StdEncoding.DecodeString(strings.TrimSpace(publicKey))
	if err != nil {
		return nil, errors.New("the access public key is not base64")
	}
	parsed, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, errors.New("the access public key is not a DER public key")
	}
	pub, ok := parsed.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, errors.New("the access public key is not an ECDSA P-256 key")
	}
	// A point that is not on the curve is refused here (and by the parse above).
	if _, err := pub.ECDH(); err != nil {
		return nil, errors.New("the access public key is not a point on P-256")
	}
	return &LinkVerifier{pub: pub, aud: audience}, nil
}

// Link checks a token at the time now, in the order the spec gives, and returns its exp (Unix
// seconds). Every failure is errLink.
func (v *LinkVerifier) Link(token string, now time.Time) (exp int64, err error) {
	// 1. The size, the three parts, the version. A carriage return or a line feed is refused before
	// anything is decoded: Go's base64 decoder skips them, so they would be a second spelling of one
	// token.
	if len(token) > maxLinkLen || strings.ContainsAny(token, "\r\n") {
		return 0, errLink
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != linkVersion {
		return 0, errLink
	}
	// 2. Base64url with no padding. Strict also refuses unused trailing bits, so there is one
	// encoding of a token and an altered last character is never the same bytes.
	enc := base64.RawURLEncoding.Strict()
	payload, err := enc.DecodeString(parts[1])
	if err != nil || len(payload) == 0 {
		return 0, errLink
	}
	sig, err := enc.DecodeString(parts[2])
	if err != nil || len(sig) == 0 {
		return 0, errLink
	}
	// 3. The signature, over the decoded payload bytes as sent: the JSON is never re-encoded.
	sum := sha256.Sum256(payload)
	if !ecdsa.VerifyASN1(v.pub, sum[:], sig) {
		return 0, errLink
	}
	// 4. Only now is the payload read.
	aud, exp, err := parsePayload(payload)
	if err != nil {
		return 0, errLink
	}
	// 5. The audience is this demo and this instance.
	if aud != v.aud {
		return 0, errLink
	}
	// 6. Not expired.
	if exp <= now.Unix() {
		return 0, errLink
	}
	// 7. Not further ahead than a link may be, even for a signature made for a later time.
	if exp-now.Unix() > maxLinkLife {
		return 0, errLink
	}
	return exp, nil
}

// parsePayload reads {"aud": string, "exp": integer}. Other fields are ignored, order and spacing
// do not matter, and anything after the object is refused.
func parsePayload(payload []byte) (aud string, exp int64, err error) {
	var p struct {
		Aud *string         `json:"aud"`
		Exp json.RawMessage `json:"exp"`
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	if err := dec.Decode(&p); err != nil {
		return "", 0, errLink
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", 0, errLink
	}
	if p.Aud == nil || len(p.Exp) == 0 {
		return "", 0, errLink
	}
	// An integer: digits only. "1.5", "1e9", "\"123\"" and "null" are not.
	text := string(p.Exp)
	if text == "" || len(text) > 18 || strings.Trim(text, "0123456789") != "" {
		return "", 0, errLink
	}
	exp, err = strconv.ParseInt(text, 10, 64)
	if err != nil {
		return "", 0, errLink
	}
	return *p.Aud, exp, nil
}

// sessionMAC is the lower-case hex of HMAC-SHA256(key = the demo's access token, message =
// "session:" + exp).
func sessionMAC(accessToken, exp string) string {
	m := hmac.New(sha256.New, []byte(accessToken))
	m.Write([]byte(sessionPrefix + exp))
	return hex.EncodeToString(m.Sum(nil))
}

// SessionCookie is the cookie's value for a link that expires at exp: "<exp>.<mac>".
func SessionCookie(accessToken string, exp int64) string {
	e := strconv.FormatInt(exp, 10)
	return e + "." + sessionMAC(accessToken, e)
}

// Session checks a cookie's value on one request, at the time now: it splits at the first ".",
// needs exp in the future and no further than a link may reach, and compares the MAC in constant
// time. It returns the exp, which ends
// the session.
func (v *LinkVerifier) Session(accessToken, value string, now time.Time) (exp int64, err error) {
	e, mac, ok := strings.Cut(value, ".")
	if !ok || e == "" || len(e) > 18 || strings.Trim(e, "0123456789") != "" {
		return 0, errLink
	}
	exp, err = strconv.ParseInt(e, 10, 64)
	if err != nil || strconv.FormatInt(exp, 10) != e {
		return 0, errLink
	}
	if exp <= now.Unix() {
		return 0, errLink
	}
	// A session reaches no further than a link may. The MAC is keyed by the access token, so anyone
	// who has the token (the link of an instance that was legacy) could compute one for any exp.
	if exp-now.Unix() > maxLinkLife {
		return 0, errLink
	}
	if !equal(mac, sessionMAC(accessToken, e)) {
		return 0, errLink
	}
	return exp, nil
}
