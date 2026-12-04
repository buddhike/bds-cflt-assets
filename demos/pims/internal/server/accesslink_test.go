package server

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"pims/internal/pipeline"
)

// The golden test vector of the Launchpad design (demos/launchpad/docs/specs/001_design.md,
// "Golden test vector"), copied exactly. It was made with a throwaway key pair whose private key
// was discarded, so it cannot be re-signed: a change to the format needs a new vector, in the
// design and in every demo.
const (
	goldenKey     = "MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEGki3yJR4hjLadhpnXs8fNyGrt/GetNZUaR+WVkNVpBugNgaLlSKF1lcuUckO1fveCGvOJ7sa30WCabFjTiZNyQ=="
	goldenAud     = "sample-demo/3f9a1c"
	goldenPayload = `{"aud":"sample-demo/3f9a1c","exp":1796342400}`
	goldenToken   = "v1.eyJhdWQiOiJzYW1wbGUtZGVtby8zZjlhMWMiLCJleHAiOjE3OTYzNDI0MDB9.MEYCIQD30X3IDR17uDUrf9CikcpxAgMS4GmDgtU5r37OV_eASAIhAPMszswCy5yrahS6uI464RAmFnyVm6quxXtfdnkzT9D0"
	goldenClock   = 1796256060
	goldenAccess  = "0123456789abcdefghijklmnopqrstuv"
	goldenCookie  = "1796342400.4c1519f05431ef43eaa481208c8e33be1ff2948e9499552a5b776d38035f2811"
	goldenExp     = 1796342400
)

// verifier is the golden key's verifier, for the demo the vector is for.
func verifier(t *testing.T, aud string) *LinkVerifier {
	t.Helper()
	v, err := NewLinkVerifier(goldenKey, aud)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func at(sec int64) time.Time { return time.Unix(sec, 0) }

// lastCharChanged returns s with its last character replaced by a different base64url one.
func lastCharChanged(s string) string {
	last := s[len(s)-1]
	repl := byte('A')
	if last == 'A' {
		repl = 'B'
	}
	return s[:len(s)-1] + string(repl)
}

func TestTheGoldenVectorIsInternallyConsistent(t *testing.T) {
	parts := strings.Split(goldenToken, ".")
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || string(payload) != goldenPayload {
		t.Fatalf("the payload of the token is %q (%v), the vector says %q", payload, err, goldenPayload)
	}
	if len(goldenToken) > maxLinkLen {
		t.Errorf("the golden token is %d bytes, over the %d the gate accepts", len(goldenToken), maxLinkLen)
	}
	// The clock the vector gives is 60 s after the link was made, and exp is 24 h after that.
	if goldenExp-goldenClock != 86340 {
		t.Errorf("exp - clock = %d, the design says 86340", goldenExp-goldenClock)
	}
}

// The table of the design's "Golden test vector": every demo's verifier must give these answers.
func TestGoldenVectorAcceptAndRefuseTable(t *testing.T) {
	parts := strings.Split(goldenToken, ".")
	version, payload, sig := parts[0], parts[1], parts[2]
	altered := base64.RawURLEncoding.EncodeToString([]byte(strings.Replace(goldenPayload, "3f9a1c", "000000", 1)))
	join := func(a, b, c string) string { return a + "." + b + "." + c }

	tests := []struct {
		name  string
		aud   string
		token string
		clock int64
		ok    bool
	}{
		{"valid", goldenAud, goldenToken, goldenClock, true},
		{"valid, last second", goldenAud, goldenToken, goldenExp - 1, true},
		{"valid, at the cap", goldenAud, goldenToken, goldenExp - 86700, true},
		{"wrong audience, other instance", "sample-demo/000000", goldenToken, goldenClock, false},
		{"wrong audience, other demo", "other-demo/3f9a1c", goldenToken, goldenClock, false},
		{"expired, at exp", goldenAud, goldenToken, goldenExp, false},
		{"expired, a day later", goldenAud, goldenToken, goldenExp + 86400, false},
		{"too far out", goldenAud, goldenToken, goldenExp - 86701, false},
		{"altered signature", goldenAud, join(version, payload, lastCharChanged(sig)), goldenClock, false},
		{"altered payload, same signature", goldenAud, join(version, altered, sig), goldenClock, false},
		{"wrong version", goldenAud, join("v2", payload, sig), goldenClock, false},
		{"padding on the payload", goldenAud, join(version, payload+"=", sig), goldenClock, false},
		{"padding on the signature", goldenAud, join(version, payload, sig+"="), goldenClock, false},
		{"the raw access token", goldenAud, goldenAccess, goldenClock, false},
		{"nothing", goldenAud, "", goldenClock, false},
		{"two parts", goldenAud, join(version, payload, "")[:len(version)+1+len(payload)], goldenClock, false},
		{"four parts", goldenAud, goldenToken + ".x", goldenClock, false},
		{"an empty signature", goldenAud, join(version, payload, ""), goldenClock, false},
		{"too long", goldenAud, goldenToken + strings.Repeat("A", maxLinkLen), goldenClock, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			exp, err := verifier(t, tc.aud).Verify(tc.token, at(tc.clock))
			if tc.ok != (err == nil) {
				t.Fatalf("Verify = %v, %v; accepted should be %v", exp, err, tc.ok)
			}
			if tc.ok && exp.Unix() != goldenExp {
				t.Errorf("exp = %d, want %d", exp.Unix(), goldenExp)
			}
		})
	}
}

func TestGoldenCookieTable(t *testing.T) {
	if got := sessionCookie(goldenAccess, at(goldenExp)); got != goldenCookie {
		t.Fatalf("the cookie for the vector is %q, the design says %q", got, goldenCookie)
	}
	exp, mac, _ := strings.Cut(goldenCookie, ".")
	tests := []struct {
		name   string
		cookie string
		token  string
		clock  int64
		ok     bool
	}{
		{"the cookie at the test clock", goldenCookie, goldenAccess, goldenClock, true},
		{"expired, at exp", goldenCookie, goldenAccess, goldenExp, false},
		{"altered mac", exp + "." + lastCharChanged(mac), goldenAccess, goldenClock, false},
		{"the exp moved", "1796342401." + mac, goldenAccess, goldenClock, false},
		{"another access token", goldenCookie, "ABCDEFGHIJKLMNOPQRSTUVWXYZ012345", goldenClock, false},
		{"no dot", exp + mac, goldenAccess, goldenClock, false},
		{"empty", "", goldenAccess, goldenClock, false},
		{"not a number", "soon." + mac, goldenAccess, goldenClock, false},
		{"a signed number", "+" + exp + "." + mac, goldenAccess, goldenClock, false},
		{"the legacy cookie", cookieValue(goldenAccess), goldenAccess, goldenClock, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := checkSessionCookie(tc.token, tc.cookie, at(tc.clock))
			if ok != tc.ok {
				t.Fatalf("checkSessionCookie = %v, %v; accepted should be %v", got, ok, tc.ok)
			}
			if ok && got.Unix() != goldenExp {
				t.Errorf("exp = %d", got.Unix())
			}
		})
	}
}

// A throwaway key of the test's own, to sign payloads the vector does not cover.
type testSigner struct {
	key *ecdsa.PrivateKey
	pub string
}

func newTestSigner(t *testing.T) testSigner {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return testSigner{key: k, pub: base64.StdEncoding.EncodeToString(der)}
}

// sign makes a link for a payload written exactly as given.
func (s testSigner) sign(t *testing.T, payload string) string {
	t.Helper()
	digest := sha256.Sum256([]byte(payload))
	sig, err := ecdsa.SignASN1(rand.Reader, s.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return "v1." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func (s testSigner) link(t *testing.T, aud string, exp time.Time) string {
	t.Helper()
	return s.sign(t, fmt.Sprintf(`{"aud":%q,"exp":%d}`, aud, exp.Unix()))
}

func TestThePayloadIsReadAfterTheSignatureAndNotRewritten(t *testing.T) {
	s := newTestSigner(t)
	v, err := NewLinkVerifier(s.pub, "demo/abc123")
	if err != nil {
		t.Fatal(err)
	}
	now := at(1_800_000_000)
	exp := now.Add(time.Hour).Unix()
	good := func(payload string) string { return fmt.Sprintf(payload, exp) }

	accepted := map[string]string{
		"exp first, then aud":     good(`{"exp":%d,"aud":"demo/abc123"}`),
		"spaces":                  good(`{ "aud" : "demo/abc123" , "exp" : %d }`),
		"fields it does not know": good(`{"aud":"demo/abc123","exp":%d,"iat":1,"note":{"a":[1]}}`),
	}
	for name, payload := range accepted {
		if got, err := v.Verify(s.sign(t, payload), now); err != nil || got.Unix() != exp {
			t.Errorf("%s: Verify = %v, %v, want it accepted", name, got, err)
		}
	}
	refused := map[string]string{
		"aud is a number":          good(`{"aud":7,"exp":%d}`),
		"aud is missing":           good(`{"exp":%d}`),
		"aud is null":              good(`{"aud":null,"exp":%d}`),
		"exp is a string":          `{"aud":"demo/abc123","exp":"1800003600"}`,
		"exp is a fraction":        `{"aud":"demo/abc123","exp":1800003600.5}`,
		"exp is in exponent form":  `{"aud":"demo/abc123","exp":1.8000036e9}`,
		"exp is missing":           `{"aud":"demo/abc123"}`,
		"exp is null":              `{"aud":"demo/abc123","exp":null}`,
		"not an object":            `["demo/abc123", 1800003600]`,
		"not JSON":                 `aud=demo/abc123`,
		"JSON and then more":       good(`{"aud":"demo/abc123","exp":%d} {}`),
		"empty":                    ``,
		"exp is in the past":       `{"aud":"demo/abc123","exp":1799999999}`,
		"exp is far in the future": `{"aud":"demo/abc123","exp":4000000000}`,
	}
	for name, payload := range refused {
		if got, err := v.Verify(s.sign(t, payload), now); err == nil {
			t.Errorf("%s: accepted, exp %v", name, got)
		}
	}
	// A link from another key never verifies, whatever it says.
	other := newTestSigner(t)
	if _, err := v.Verify(other.link(t, "demo/abc123", now.Add(time.Hour)), now); err == nil {
		t.Error("a link signed by another key was accepted")
	}
}

func TestOnlyAnECDSAP256KeyIsAKey(t *testing.T) {
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	der, _ := x509.MarshalPKIXPublicKey(&p384.PublicKey)
	for name, key := range map[string]string{
		"empty":         "",
		"not base64":    "***",
		"not a key":     base64.StdEncoding.EncodeToString([]byte("hello")),
		"P-384":         base64.StdEncoding.EncodeToString(der),
		"the key's DER": strings.TrimRight(goldenKey, "=") + "A", // no longer valid DER
	} {
		if _, err := NewLinkVerifier(key, goldenAud); err == nil {
			t.Errorf("%s: NewLinkVerifier accepted it", name)
		}
	}
	for _, aud := range []string{"", "default", "  "} {
		if _, err := NewLinkVerifier(goldenKey, aud); err == nil {
			t.Errorf("audience %q accepted", aud)
		}
	}
	if _, err := NewLinkVerifier(" "+goldenKey+"\n", goldenAud); err != nil {
		t.Errorf("surrounding whitespace in the key was not tolerated: %v", err)
	}
}

// signedRig is a demo that takes only signed links, for the golden vector's audience, with a
// clock the test moves.
func signedRig(t *testing.T, key, aud string, clock *int64) *rig {
	t.Helper()
	env := fullEnv()
	env["PIMS_ACCESS_TOKEN"], env["PIMS_ACCESS_PUBLIC_KEY"], env["PIMS_LAUNCHPAD_AUD"] = goldenAccess, key, aud
	cfg, err := load(env)
	if err != nil {
		t.Fatal(err)
	}
	return newRigCfg(t, cfg, fakeDeps(nil), func(s *Service) {
		if clock != nil {
			s.now = func() time.Time { return at(*clock) }
		}
	})
}

func cookieOf(res *http.Response) *http.Cookie {
	for _, c := range res.Cookies() {
		if c.Name == CookieName {
			return c
		}
	}
	return nil
}

func TestASignedLinkOpensTheDemoWithACookieThatEndsWhereTheLinkDoes(t *testing.T) {
	clock := int64(goldenClock)
	r := signedRig(t, goldenKey, goldenAud, &clock)
	c := r.client()

	res, _ := do(t, c, "GET", r.srv.URL+"/?"+AccessParam+"="+goldenToken+"&keep=1", "", nil)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/?keep=1" {
		t.Fatalf("status %d, location %q", res.StatusCode, res.Header.Get("Location"))
	}
	ck := cookieOf(res)
	if ck == nil || ck.Value != goldenCookie {
		t.Fatalf("cookie = %+v, want the vector's %q", ck, goldenCookie)
	}
	if ck.MaxAge != goldenExp-goldenClock || !ck.HttpOnly || ck.SameSite != http.SameSiteLaxMode || ck.Path != "/" {
		t.Errorf("cookie attributes: %+v, want Max-Age %d, HttpOnly, Lax, Path /", ck, goldenExp-goldenClock)
	}
	if strings.Contains(ck.Value, goldenAccess) {
		t.Error("the cookie holds the access token")
	}
	if res, _ := do(t, c, "GET", r.srv.URL+"/api/state", "", nil); res.StatusCode != http.StatusOK {
		t.Errorf("with the cookie: %d", res.StatusCode)
	}

	// A link can be used again until it expires.
	if res, _ := do(t, r.client(), "GET", r.srv.URL+"/?"+AccessParam+"="+goldenToken, "", nil); res.StatusCode != http.StatusSeeOther {
		t.Errorf("the link's second use: %d", res.StatusCode)
	}

	// The cookie is checked on every request: at exp it stops working, though the browser still holds it.
	clock = goldenExp - 1
	if res, _ := do(t, c, "GET", r.srv.URL+"/api/state", "", nil); res.StatusCode != http.StatusOK {
		t.Errorf("one second before exp: %d", res.StatusCode)
	}
	clock = goldenExp
	for _, p := range []string{"/api/state", "/"} {
		if res, _ := do(t, c, "GET", r.srv.URL+p, "", nil); res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s at exp: %d, want 401", p, res.StatusCode)
		}
	}
	if res, _ := do(t, c, "POST", r.srv.URL+"/api/simulation/stop", "", post); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("a stop at exp: %d, want 401", res.StatusCode)
	}
	// And the link itself is refused after exp.
	if res, _ := do(t, r.client(), "GET", r.srv.URL+"/?"+AccessParam+"="+goldenToken, "", nil); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("the link after exp: %d", res.StatusCode)
	}
}

func TestWithAKeySetTheRawAccessTokenIsRefused(t *testing.T) {
	clock := int64(goldenClock)
	r := signedRig(t, goldenKey, goldenAud, &clock)
	res, _ := do(t, r.client(), "GET", r.srv.URL+"/?"+AccessParam+"="+goldenAccess, "", nil)
	if res.StatusCode != http.StatusUnauthorized || cookieOf(res) != nil {
		t.Errorf("raw token: %d, cookie %+v", res.StatusCode, cookieOf(res))
	}
	// Nor does the legacy cookie, which anyone could compute from the token, open it.
	c := r.client()
	req, _ := http.NewRequest("GET", r.srv.URL+"/api/state", nil)
	req.AddCookie(&http.Cookie{Name: CookieName, Value: cookieValue(goldenAccess)})
	if res, err := c.Do(req); err != nil || res.StatusCode != http.StatusUnauthorized {
		t.Errorf("legacy cookie in signed mode: %v %v", res, err)
	}
	// An altered cookie is refused too.
	exp, mac, _ := strings.Cut(goldenCookie, ".")
	req, _ = http.NewRequest("GET", r.srv.URL+"/api/state", nil)
	req.AddCookie(&http.Cookie{Name: CookieName, Value: exp + "." + lastCharChanged(mac)})
	if res, err := c.Do(req); err != nil || res.StatusCode != http.StatusUnauthorized {
		t.Errorf("altered cookie: %v %v", res, err)
	}
}

func TestALinkForAnotherInstanceOpensNothing(t *testing.T) {
	clock := int64(goldenClock)
	r := signedRig(t, goldenKey, "sample-demo/000000", &clock)
	res, _ := do(t, r.client(), "GET", r.srv.URL+"/?"+AccessParam+"="+goldenToken, "", nil)
	if res.StatusCode != http.StatusUnauthorized {
		t.Errorf("a link for sample-demo/3f9a1c on sample-demo/000000: %d", res.StatusCode)
	}
}

func TestWithoutAKeyALinkIsNotTheAccessToken(t *testing.T) {
	// The compatibility switch: an empty key is the legacy mode exactly, so the raw token opens the
	// demo and a signed link, which is not the token, does not.
	r := newRig(t, nil)
	res, _ := do(t, r.client(), "GET", r.srv.URL+"/?"+AccessParam+"="+goldenToken, "", nil)
	if res.StatusCode != http.StatusUnauthorized {
		t.Errorf("a signed link on a legacy demo: %d", res.StatusCode)
	}
	res, _ = do(t, r.client(), "GET", r.srv.URL+"/?"+AccessParam+"="+r.tok, "", nil)
	ck := cookieOf(res)
	if res.StatusCode != http.StatusSeeOther || ck == nil || ck.Value != cookieValue(r.tok) || ck.MaxAge != 7*24*3600 {
		t.Errorf("legacy: %d %+v, want the cookie it always had, for seven days", res.StatusCode, ck)
	}
}

func TestAServerWhoseKeyDoesNotParseDoesNotStart(t *testing.T) {
	cfg := testConfig(t)
	cfg.AccessPublicKey, cfg.LaunchpadAud = "not a key", goldenAud
	if _, err := New(cfg, nil, func(*slog.Logger) (pipeline.Deps, error) { return fakeDeps(nil), nil }); err == nil {
		t.Fatal("New succeeded with a key that does not parse: it would have fallen back to the legacy token")
	}
}

func TestAnEventStreamEndsWhereTheSessionDoes(t *testing.T) {
	s := newTestSigner(t)
	r := signedRig(t, s.pub, "sample-demo/3f9a1c", nil) // the real clock
	exp := time.Now().Add(2 * time.Second).Truncate(time.Second).Add(time.Second)
	c := r.client()
	if res, _ := do(t, c, "GET", r.srv.URL+"/?"+AccessParam+"="+s.link(t, "sample-demo/3f9a1c", exp), "", nil); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("the link: %d", res.StatusCode)
	}
	req, _ := http.NewRequest("GET", r.srv.URL+"/api/events", nil)
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("events: %d", res.StatusCode)
	}
	done := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
		}
		close(done)
	}()
	select {
	case <-done:
		if time.Now().Before(exp.Add(-time.Second)) {
			t.Errorf("the stream ended at %v, well before the session's %v", time.Now(), exp)
		}
	case <-time.After(time.Until(exp) + 5*time.Second):
		t.Fatal("the stream outlived its session")
	}
	// The browser's reconnect meets the gate and is refused.
	if res, _ := do(t, c, "GET", r.srv.URL+"/api/events", "", nil); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("reconnecting after exp: %d", res.StatusCode)
	}
}

func TestALegacyStreamHasNoExpiry(t *testing.T) {
	r := newRig(t, nil)
	c := r.signedIn(t)
	req, _ := http.NewRequest("GET", r.srv.URL+"/api/events", nil)
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	ended := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
		}
		close(ended)
	}()
	select {
	case <-ended:
		t.Error("a legacy stream ended by itself")
	case <-time.After(300 * time.Millisecond):
	}
}

// Go's base64 decoder skips \r and \n, so a token with one in it decodes to the same bytes as
// the token without: a second spelling of one link. The gate refuses it before decoding.
func TestATokenWithANewlineInItIsRefusedBeforeItIsDecoded(t *testing.T) {
	parts := strings.Split(goldenToken, ".")
	payload, sig := parts[1], parts[2]
	// The premise: the decoder does skip them, so the signature would verify if the gate let it by.
	skipped, err := base64.RawURLEncoding.Strict().DecodeString(payload[:10] + "\n" + payload[10:])
	if err != nil || string(skipped) != goldenPayload {
		t.Fatalf("the decoder no longer skips newlines (%v, %q): this test needs a new premise", err, skipped)
	}
	v := verifier(t, goldenAud)
	if _, err := v.Verify(goldenToken, at(goldenClock)); err != nil {
		t.Fatalf("the plain token is refused: %v", err)
	}
	for name, token := range map[string]string{
		"LF in the payload":   "v1." + payload[:10] + "\n" + payload[10:] + "." + sig,
		"CR in the payload":   "v1." + payload[:10] + "\r" + payload[10:] + "." + sig,
		"CRLF in the payload": "v1." + payload[:10] + "\r\n" + payload[10:] + "." + sig,
		"LF in the signature": "v1." + payload + "." + sig[:7] + "\n" + sig[7:],
		"LF at the end":       goldenToken + "\n",
		"CR at the end":       goldenToken + "\r",
		"LF at the start":     "\n" + goldenToken,
		"LF after the dot":    "v1.\n" + payload + "." + sig,
	} {
		if exp, err := v.Verify(token, at(goldenClock)); err == nil {
			t.Errorf("%s: accepted, exp %v", name, exp)
		}
	}

	// And through the gate: a link that carries %0A is not a way in.
	clock := int64(goldenClock)
	r := signedRig(t, goldenKey, goldenAud, &clock)
	res, _ := do(t, r.client(), "GET", r.srv.URL+"/?"+AccessParam+"="+"v1."+payload[:10]+"%0A"+payload[10:]+"."+sig, "", nil)
	if res.StatusCode != http.StatusUnauthorized || cookieOf(res) != nil {
		t.Errorf("the gate with %%0A in the link: %d, cookie %+v", res.StatusCode, cookieOf(res))
	}
}

// The cap is compared in whole seconds, so no exp can overflow it: an exp near the top of the
// range is just a very long life, and is refused like one.
func TestAnExpThatWouldWrapADurationIsRefused(t *testing.T) {
	s := newTestSigner(t)
	v, err := NewLinkVerifier(s.pub, "demo/abc123")
	if err != nil {
		t.Fatal(err)
	}
	now := at(1_800_000_000)
	link := func(exp int64) string { return s.sign(t, fmt.Sprintf(`{"aud":"demo/abc123","exp":%d}`, exp)) }
	for name, exp := range map[string]int64{
		"the largest int64":                     math.MaxInt64,
		"one below it":                          math.MaxInt64 - 1,
		"the first exp whose nanoseconds wrap":  math.MaxInt64/1_000_000_000 + 1,
		"2 to the 62":                           1 << 62,
		"the smallest int64":                    math.MinInt64,
		"the cap and one second":                now.Unix() + 86400 + 300 + 1,
		"a lifetime that fits an int32 of days": now.Unix() + 3_000_000_000,
	} {
		if got, err := v.Verify(link(exp), now); err == nil {
			t.Errorf("%s (%d): accepted, exp %v", name, exp, got)
		}
	}
	// The cap itself is still accepted: 24 hours and 5 minutes to the second.
	if got, err := v.Verify(link(now.Unix()+86400+300), now); err != nil || got.Unix() != now.Unix()+86700 {
		t.Errorf("exactly the cap: %v, %v", got, err)
	}
}

// The cookie is held to the cap too, so a cookie minted for a far-future exp, which the access
// token's holder can compute, is no more use than a link for one.
func TestACookieForAFarFutureExpIsRefused(t *testing.T) {
	now := at(goldenClock)
	for name, exp := range map[string]int64{
		"a year":                  goldenClock + 365*86400,
		"ten years":               goldenClock + 10*365*86400,
		"just over the cap":       goldenClock + 86400 + 300 + 1,
		"the largest int64":       math.MaxInt64,
		"a cookie that overflows": math.MaxInt64 - goldenClock,
	} {
		if got, ok := checkSessionCookie(goldenAccess, sessionCookie(goldenAccess, at(exp)), now); ok {
			t.Errorf("%s: a cookie that the access token signs for exp %d was accepted until %v", name, exp, got)
		}
	}
	// The golden cookie itself is for an exp 86340 s away: inside the cap at the test clock, outside it a second earlier than the cap allows.
	if _, ok := checkSessionCookie(goldenAccess, goldenCookie, at(goldenExp-86700)); !ok {
		t.Error("the golden cookie at exactly the cap was refused")
	}
	if _, ok := checkSessionCookie(goldenAccess, goldenCookie, at(goldenExp-86701)); ok {
		t.Error("the golden cookie one second past the cap was accepted")
	}

	// Through the gate.
	clock := int64(goldenClock)
	r := signedRig(t, goldenKey, goldenAud, &clock)
	req, _ := http.NewRequest("GET", r.srv.URL+"/api/state", nil)
	req.AddCookie(&http.Cookie{Name: CookieName, Value: sessionCookie(goldenAccess, at(goldenClock+10*365*86400))})
	if res, err := r.client().Do(req); err != nil || res.StatusCode != http.StatusUnauthorized {
		t.Errorf("a far-future cookie at the gate: %v %v", res, err)
	}
}

// A link in the address bar must not outlive the click: in the signed mode a valid link is
// answered with a fresh cookie and a redirect to the clean address, even for a browser that
// already has a good cookie. A bad link beside a good cookie is ignored, as before.
func TestAValidLinkIsRedirectedAwayEvenWhenTheBrowserHasACookie(t *testing.T) {
	clock := int64(goldenClock)
	r := signedRig(t, goldenKey, goldenAud, &clock)
	c := r.client()
	if res, _ := do(t, c, "GET", r.srv.URL+"/?"+AccessParam+"="+goldenToken, "", nil); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("the first use: %d", res.StatusCode)
	}
	// The same browser, cookie in hand, follows the link again.
	res, _ := do(t, c, "GET", r.srv.URL+"/?"+AccessParam+"="+goldenToken+"&keep=1", "", nil)
	ck := cookieOf(res)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/?keep=1" || ck == nil || ck.Value != goldenCookie || ck.MaxAge != goldenExp-goldenClock {
		t.Fatalf("a valid link beside a valid cookie: %d, location %q, cookie %+v, want 303 to the clean address with a fresh cookie", res.StatusCode, res.Header.Get("Location"), ck)
	}
	// A link that is not valid, beside a valid cookie, is not a reason to refuse the cookie.
	res, body := do(t, c, "GET", r.srv.URL+"/?"+AccessParam+"="+lastCharChanged(goldenToken), "", nil)
	if res.StatusCode != http.StatusOK || !strings.Contains(body, "PIMS") || cookieOf(res) != nil {
		t.Errorf("a bad link beside a good cookie: %d %q, want the page and no new cookie", res.StatusCode, body)
	}
	// And a bad link with no cookie is still 401.
	if res, _ := do(t, r.client(), "GET", r.srv.URL+"/?"+AccessParam+"="+lastCharChanged(goldenToken), "", nil); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("a bad link and no cookie: %d", res.StatusCode)
	}
	// A POST with the link in the address is not a sign-in: only a GET is.
	if res, _ := do(t, c, "POST", r.srv.URL+"/api/simulation/stop?"+AccessParam+"="+goldenToken, "", post); res.StatusCode == http.StatusSeeOther {
		t.Error("a POST was redirected as a sign-in")
	}
}

func TestInTheLegacyModeACookieStillComesBeforeTheToken(t *testing.T) {
	// Exactly today's behaviour: a browser with the cookie is served, with the token left in the address.
	r := newRig(t, nil)
	c := r.signedIn(t)
	res, body := do(t, c, "GET", r.srv.URL+"/?"+AccessParam+"="+r.tok, "", nil)
	if res.StatusCode != http.StatusOK || !strings.Contains(body, "PIMS") {
		t.Errorf("legacy cookie plus token: %d %q", res.StatusCode, body)
	}
}
