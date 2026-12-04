package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The golden vector of demos/launchpad/docs/specs/001_design.md ("Golden test vector"), copied
// exactly. It was made with a throwaway key pair whose private half was discarded. Launchpad's
// signer and every demo's verifier are tested against it, so the copies cannot drift.
const (
	goldenPublicKey   = "MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEGki3yJR4hjLadhpnXs8fNyGrt/GetNZUaR+WVkNVpBugNgaLlSKF1lcuUckO1fveCGvOJ7sa30WCabFjTiZNyQ=="
	goldenAud         = "sample-demo/3f9a1c"
	goldenPayload     = `{"aud":"sample-demo/3f9a1c","exp":1796342400}`
	goldenToken       = "v1.eyJhdWQiOiJzYW1wbGUtZGVtby8zZjlhMWMiLCJleHAiOjE3OTYzNDI0MDB9.MEYCIQD30X3IDR17uDUrf9CikcpxAgMS4GmDgtU5r37OV_eASAIhAPMszswCy5yrahS6uI464RAmFnyVm6quxXtfdnkzT9D0"
	goldenClock       = int64(1796256060) // 2026-12-03T00:01:00Z
	goldenExp         = int64(1796342400) // 2026-12-04T00:00:00Z
	goldenAccessToken = "0123456789abcdefghijklmnopqrstuv"
	goldenCookie      = "1796342400.4c1519f05431ef43eaa481208c8e33be1ff2948e9499552a5b776d38035f2811"
)

func goldenKey(t *testing.T) *ecdsa.PublicKey {
	t.Helper()
	key, err := ParseAccessPublicKey(goldenPublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func verifierFor(t *testing.T, aud string, at int64) *linkVerifier {
	t.Helper()
	return &linkVerifier{key: goldenKey(t), aud: aud, now: func() time.Time { return time.Unix(at, 0) }}
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func TestGoldenPayloadIsTheTokensPayload(t *testing.T) {
	parts := strings.Split(goldenToken, ".")
	got, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || string(got) != goldenPayload {
		t.Fatalf("the token's payload is %q (%v), want %q", got, err, goldenPayload)
	}
}

// The accept and refuse table of the spec, row by row.
func TestSignedLinkAgainstTheGoldenVector(t *testing.T) {
	parts := strings.Split(goldenToken, ".")
	version, payload, sig := parts[0], parts[1], parts[2]
	join := func(p ...string) string { return strings.Join(p, ".") }
	altered := b64([]byte(`{"aud":"sample-demo/000000","exp":1796342400}`))
	lastChar := func(s string) string {
		c := byte('A')
		if s[len(s)-1] == 'A' {
			c = 'B'
		}
		return s[:len(s)-1] + string(c)
	}

	cases := []struct {
		name  string
		aud   string
		clock int64
		token string
		ok    bool
	}{
		{"valid", goldenAud, goldenClock, goldenToken, true},
		{"valid, last second", goldenAud, goldenExp - 1, goldenToken, true},
		{"valid, at the cap", goldenAud, goldenExp - 86700, goldenToken, true},
		{"wrong instance", "sample-demo/000000", goldenClock, goldenToken, false},
		{"wrong demo", "other-demo/3f9a1c", goldenClock, goldenToken, false},
		{"expired, at exp", goldenAud, goldenExp, goldenToken, false},
		{"expired, a day later", goldenAud, goldenExp + 86400, goldenToken, false},
		{"too far out, one second past the cap", goldenAud, goldenExp - 86701, goldenToken, false},
		{"altered signature", goldenAud, goldenClock, join(version, payload, lastChar(sig)), false},
		{"altered payload, same signature", goldenAud, goldenClock, join(version, altered, sig), false},
		{"wrong version", goldenAud, goldenClock, join("v2", payload, sig), false},
		{"padding on the payload", goldenAud, goldenClock, join(version, payload+"=", sig), false},
		{"padding on the signature", goldenAud, goldenClock, join(version, payload, sig+"="), false},
		{"the raw access token", goldenAud, goldenClock, goldenAccessToken, false},
		{"nothing", goldenAud, goldenClock, "", false},
		{"two parts", goldenAud, goldenClock, join(version, payload), false},
		{"four parts", goldenAud, goldenClock, join(version, payload, sig, "x"), false},
		{"a newline the decoder would skip", goldenAud, goldenClock, join(version, payload[:10]+"\n"+payload[10:], sig), false},
		{"a carriage return", goldenAud, goldenClock, join(version, payload, sig[:10]+"\r"+sig[10:]), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			exp, err := verifierFor(t, c.aud, c.clock).verify(c.token)
			if c.ok && (err != nil || exp != goldenExp) {
				t.Fatalf("refused: exp=%d err=%v", exp, err)
			}
			if !c.ok && err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestSessionCookieAgainstTheGoldenVector(t *testing.T) {
	if got := signedCookieValue(goldenAccessToken, goldenExp); got != goldenCookie {
		t.Fatalf("the cookie for the golden token and exp is %q, want %q", got, goldenCookie)
	}
	at := func(sec int64) time.Time { return time.Unix(sec, 0) }
	if exp, ok := checkSignedCookie(goldenAccessToken, goldenCookie, at(goldenClock)); !ok || exp != goldenExp {
		t.Errorf("the golden cookie at the test clock: exp=%d ok=%v", exp, ok)
	}
	if _, ok := checkSignedCookie(goldenAccessToken, goldenCookie, at(goldenExp-1)); !ok {
		t.Error("refused in the last second")
	}
	mac := strings.TrimPrefix(goldenCookie, "1796342400.")
	flip := func(s string) string {
		if s[len(s)-1] == '0' {
			return s[:len(s)-1] + "1"
		}
		return s[:len(s)-1] + "0"
	}
	for name, c := range map[string]struct {
		cookie string
		clock  int64
		token  string
	}{
		"expired, at exp":                   {goldenCookie, goldenExp, goldenAccessToken},
		"expired, later":                    {goldenCookie, goldenExp + 1, goldenAccessToken},
		"altered mac":                       {"1796342400." + flip(mac), goldenClock, goldenAccessToken},
		"a later exp with the same mac":     {"1796428800." + mac, goldenClock, goldenAccessToken},
		"another access token":              {goldenCookie, goldenClock, strings.ToUpper(goldenAccessToken)},
		"a plus sign in front of the exp":   {"+1796342400." + mac, goldenClock, goldenAccessToken},
		"a leading zero":                    {"01796342400." + mac, goldenClock, goldenAccessToken},
		"no dot, as a legacy cookie has it": {cookieValue(goldenAccessToken), goldenClock, goldenAccessToken},
		"empty":                             {"", goldenClock, goldenAccessToken},
		"only a dot":                        {".", goldenClock, goldenAccessToken},
		"no mac":                            {"1796342400.", goldenClock, goldenAccessToken},
	} {
		if _, ok := checkSignedCookie(c.token, c.cookie, at(c.clock)); ok {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A cookie is checked for its lifetime as well as its MAC. The MAC is made with the access token,
// so anyone who holds the token can make a cookie for any exp, and a far-future one would be a
// session that never ends. A link cannot be made for later than the cap, so neither may a cookie.
func TestASessionCookieIsCappedLikeALink(t *testing.T) {
	now := time.Unix(goldenClock, 0)
	cases := []struct {
		name string
		exp  int64
		ok   bool
	}{
		{"exp one second ahead", goldenClock + 1, true},
		{"exp exactly at the cap", goldenClock + 86700, true},
		{"exp one second past the cap", goldenClock + 86701, false},
		{"exp a week ahead", goldenClock + 7*86400, false},
		{"exp a century ahead", goldenClock + 100*365*86400, false},
		{"exp the largest int", math.MaxInt64, false},
	}
	for _, c := range cases {
		_, ok := checkSignedCookie(goldenAccessToken, signedCookieValue(goldenAccessToken, c.exp), now)
		if ok != c.ok {
			t.Errorf("%s: accepted=%v, want %v", c.name, ok, c.ok)
		}
	}
}

// mint signs payload with key, as Launchpad's signer would, but with a payload the test chooses.
func mint(t *testing.T, key *ecdsa.PrivateKey, payload string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(payload))
	sig, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return "v1." + b64([]byte(payload)) + "." + b64(sig)
}

// A signature proves who made a payload, not that it says anything sensible, so the payload is
// read strictly after it verifies.
func TestSignedPayloadsAreReadStrictly(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	v := &linkVerifier{key: &key.PublicKey, aud: goldenAud, now: func() time.Time { return time.Unix(goldenClock, 0) }}
	big := `{"aud":"sample-demo/3f9a1c","exp":1796342400,"pad":"` + strings.Repeat("x", 500) + `"}`

	accepted := map[string]string{
		"unknown fields are ignored":     `{"aud":"sample-demo/3f9a1c","exp":1796342400,"note":"hi","n":[1,2]}`,
		"the order and spacing are free": ` { "exp" : 1796342400 ,  "aud" : "sample-demo/3f9a1c" } `,
	}
	for name, p := range accepted {
		if exp, err := v.verify(mint(t, key, p)); err != nil || exp != goldenExp {
			t.Errorf("%s: exp=%d err=%v", name, exp, err)
		}
	}

	refused := map[string]string{
		"exp as a string":        `{"aud":"sample-demo/3f9a1c","exp":"1796342400"}`,
		"exp as a float":         `{"aud":"sample-demo/3f9a1c","exp":1796342400.0}`,
		"exp with an exponent":   `{"aud":"sample-demo/3f9a1c","exp":1.7963424e9}`,
		"exp missing":            `{"aud":"sample-demo/3f9a1c"}`,
		"exp null":               `{"aud":"sample-demo/3f9a1c","exp":null}`,
		"exp the largest int":    `{"aud":"sample-demo/3f9a1c","exp":` + strconv.FormatInt(math.MaxInt64, 10) + `}`,
		"exp beyond an int":      `{"aud":"sample-demo/3f9a1c","exp":99999999999999999999}`,
		"exp negative":           `{"aud":"sample-demo/3f9a1c","exp":-1}`,
		"aud missing":            `{"exp":1796342400}`,
		"aud a number":           `{"aud":7,"exp":1796342400}`,
		"aud a list":             `{"aud":["sample-demo/3f9a1c"],"exp":1796342400}`,
		"aud with a suffix":      `{"aud":"sample-demo/3f9a1cc","exp":1796342400}`,
		"not an object":          `[1796342400]`,
		"not JSON":               `sample-demo/3f9a1c`,
		"data after the object":  `{"aud":"sample-demo/3f9a1c","exp":1796342400}x`,
		"two objects":            `{"aud":"sample-demo/3f9a1c","exp":1796342400}{}`,
		"over 512 bytes, signed": big,
	}
	for name, p := range refused {
		if exp, err := v.verify(mint(t, key, p)); err == nil {
			t.Errorf("%s: accepted with exp=%d", name, exp)
		}
	}
	if len(mint(t, key, big)) <= maxLinkBytes {
		t.Fatal("the oversize case is not oversize")
	}

	// The golden key does not verify a link another key signed.
	if _, err := verifierFor(t, goldenAud, goldenClock).verify(mint(t, key, goldenPayload)); err == nil {
		t.Error("a link signed by another key was accepted")
	}
}

func TestParseAccessPublicKey(t *testing.T) {
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	p384der, _ := x509.MarshalPKIXPublicKey(&p384.PublicKey)
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	rsader, _ := x509.MarshalPKIXPublicKey(&rsaKey.PublicKey)
	p256, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	p256der, _ := x509.MarshalPKIXPublicKey(&p256.PublicKey)

	if _, err := ParseAccessPublicKey(goldenPublicKey); err != nil {
		t.Errorf("the golden key: %v", err)
	}
	if _, err := ParseAccessPublicKey(" " + base64.StdEncoding.EncodeToString(p256der) + "\n"); err != nil {
		t.Errorf("a P-256 key with white space around it: %v", err)
	}
	for name, in := range map[string]string{
		"empty":         "",
		"not base64":    "!!!",
		"not DER":       "AAAA",
		"a P-384 key":   base64.StdEncoding.EncodeToString(p384der),
		"an RSA key":    base64.StdEncoding.EncodeToString(rsader),
		"without pad":   strings.TrimRight(goldenPublicKey, "="),
		"the signature": strings.Split(goldenToken, ".")[2],
	} {
		if _, err := ParseAccessPublicKey(in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
