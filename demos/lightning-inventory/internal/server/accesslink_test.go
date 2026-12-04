package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The golden test vector of demos/launchpad/docs/specs/001_design.md ("Golden test vector"): one
// fixed public key and one signed token, which Launchpad's signer and every demo's verifier are
// tested against, so the copies cannot drift. It was made with a key pair whose private half was
// discarded. A change to the format needs a new vector, so do not edit these.
const (
	goldenKey      = "MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEGki3yJR4hjLadhpnXs8fNyGrt/GetNZUaR+WVkNVpBugNgaLlSKF1lcuUckO1fveCGvOJ7sa30WCabFjTiZNyQ=="
	goldenAud      = "sample-demo/3f9a1c"
	goldenPayload  = `{"aud":"sample-demo/3f9a1c","exp":1796342400}`
	goldenToken    = "v1.eyJhdWQiOiJzYW1wbGUtZGVtby8zZjlhMWMiLCJleHAiOjE3OTYzNDI0MDB9.MEYCIQD30X3IDR17uDUrf9CikcpxAgMS4GmDgtU5r37OV_eASAIhAPMszswCy5yrahS6uI464RAmFnyVm6quxXtfdnkzT9D0"
	goldenClock    = 1796256060 // 2026-12-03T00:01:00Z, 60 s after the link was made
	goldenAccess   = "0123456789abcdefghijklmnopqrstuv"
	goldenCookie   = "1796342400.4c1519f05431ef43eaa481208c8e33be1ff2948e9499552a5b776d38035f2811"
	goldenExp      = 1796342400 // 2026-12-04T00:00:00Z
	goldenOtherAud = "sample-demo/000000"
)

func at(unix int64) time.Time { return time.Unix(unix, 0) }

func goldenVerifier(t *testing.T, aud string) *LinkVerifier {
	t.Helper()
	v, err := NewLinkVerifier(goldenKey, aud)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// withChar returns s with its last character changed to another that is valid base64url.
func withLastCharChanged(s string) string {
	last := s[len(s)-1]
	repl := byte('A')
	if last == 'A' {
		repl = 'B'
	}
	return s[:len(s)-1] + string(repl)
}

func b64(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

// The accept/refuse table of the spec, run against the golden vector. Every case sets the clock to
// a fixed value and never reads the time.
func TestGoldenVectorLinks(t *testing.T) {
	parts := strings.Split(goldenToken, ".")
	if len(parts) != 3 || string(mustDecode(t, parts[1])) != goldenPayload {
		t.Fatal("the vector's payload is not the payload the spec shows: the copy of the vector is wrong")
	}
	cases := []struct {
		name  string
		aud   string
		token string
		clock int64
		want  bool
	}{
		{"valid", goldenAud, goldenToken, goldenClock, true},
		{"valid, last second", goldenAud, goldenToken, goldenExp - 1, true},
		{"valid, at the cap", goldenAud, goldenToken, goldenExp - 86700, true},
		{"wrong audience, another instance", goldenOtherAud, goldenToken, goldenClock, false},
		{"wrong audience, another demo", "other-demo/3f9a1c", goldenToken, goldenClock, false},
		{"expired at exp", goldenAud, goldenToken, goldenExp, false},
		{"expired later", goldenAud, goldenToken, goldenExp + 3600, false},
		{"too far out", goldenAud, goldenToken, goldenExp - 86701, false},
		{"altered signature", goldenAud, withLastCharChanged(goldenToken), goldenClock, false},
		{"altered payload, same signature", goldenAud, "v1." + b64(`{"aud":"sample-demo/000000","exp":1796342400}`) + "." + parts[2], goldenClock, false},
		{"altered payload, later exp", goldenAud, "v1." + b64(`{"aud":"sample-demo/3f9a1c","exp":1796342401}`) + "." + parts[2], goldenClock, false},
		{"wrong version", goldenAud, "v2." + parts[1] + "." + parts[2], goldenClock, false},
		{"no version", goldenAud, parts[1] + "." + parts[2], goldenClock, false},
		{"padding on the payload", goldenAud, "v1." + parts[1] + "=." + parts[2], goldenClock, false},
		{"padding on the signature", goldenAud, "v1." + parts[1] + "." + parts[2] + "=", goldenClock, false},
		{"a fourth part", goldenAud, goldenToken + ".x", goldenClock, false},
		{"two parts", goldenAud, parts[0] + "." + parts[1], goldenClock, false},
		{"empty", goldenAud, "", goldenClock, false},
		{"the raw access token", goldenAud, goldenAccess, goldenClock, false},
		{"standard base64 characters in the payload", goldenAud, "v1." + strings.ReplaceAll(parts[1], "-", "+") + "+." + parts[2], goldenClock, false},
		{"longer than 512 bytes", goldenAud, goldenToken + strings.Repeat("A", 512), goldenClock, false},
	}
	for _, c := range cases {
		exp, err := goldenVerifier(t, c.aud).Link(c.token, at(c.clock))
		if c.want {
			if err != nil || exp != goldenExp {
				t.Errorf("%s: refused (%v), or exp %d, want accepted with exp %d", c.name, err, exp, int64(goldenExp))
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
}

func mustDecode(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A bit that base64 does not use must not make a second spelling of the same token. With a lenient
// decoder the altered last character of a payload or a signature could still be the same bytes,
// and a token that is "altered" would verify.
func TestOnlyOneSpellingOfATokenVerifies(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	v, err := NewLinkVerifier(base64.StdEncoding.EncodeToString(der), goldenAud)
	if err != nil {
		t.Fatal(err)
	}
	// 46 bytes: the last character carries 4 bits that are not data.
	payload := `{"aud":"sample-demo/3f9a1c","exp":` + strconv.Itoa(goldenExp) + `} `
	sum := sha256.Sum256([]byte(payload))
	sig, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	enc := b64(payload)
	token := "v1." + enc + "." + base64.RawURLEncoding.EncodeToString(sig)
	if _, err := v.Link(token, at(goldenClock)); err != nil {
		t.Fatalf("the honest spelling: %v", err)
	}
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	last := strings.IndexByte(alphabet, enc[len(enc)-1])
	spelled := enc[:len(enc)-1] + string(alphabet[last|1])
	if spelled == enc {
		spelled = enc[:len(enc)-1] + string(alphabet[last&^1])
	}
	lenient, err := base64.RawURLEncoding.DecodeString(spelled)
	if err != nil || string(lenient) != payload {
		t.Fatalf("the test's spelling is not the same bytes (%v): the test is wrong", err)
	}
	if _, err := v.Link("v1."+spelled+"."+base64.RawURLEncoding.EncodeToString(sig), at(goldenClock)); err == nil {
		t.Error("another spelling of the same payload verified: the decode is not strict")
	}
}

// What a payload may and may not look like once the signature has held. A signature over any bytes
// is made with the test's own key here.
func TestThePayloadIsReadStrictly(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	v, err := NewLinkVerifier(base64.StdEncoding.EncodeToString(der), goldenAud)
	if err != nil {
		t.Fatal(err)
	}
	sign := func(payload string) string {
		sum := sha256.Sum256([]byte(payload))
		sig, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		return "v1." + b64(payload) + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	now := at(goldenClock)
	exp := strconv.Itoa(goldenExp)
	ok := map[string]string{
		"the golden shape":                  `{"aud":"sample-demo/3f9a1c","exp":` + exp + `}`,
		"the other order":                   `{"exp":` + exp + `,"aud":"sample-demo/3f9a1c"}`,
		"spaces":                            ` { "aud" : "sample-demo/3f9a1c" , "exp" : ` + exp + ` } `,
		"fields it does not know":           `{"aud":"sample-demo/3f9a1c","exp":` + exp + `,"iat":1,"extra":{"a":1}}`,
		"a newline after the object":        `{"aud":"sample-demo/3f9a1c","exp":` + exp + "}\n",
		"a signature made with the own key": `{"aud":"sample-demo/3f9a1c","exp":` + exp + `}`,
	}
	for name, p := range ok {
		if got, err := v.Link(sign(p), now); err != nil || got != goldenExp {
			t.Errorf("%s: %v, %d", name, err, got)
		}
	}
	bad := map[string]string{
		"exp as a string":         `{"aud":"sample-demo/3f9a1c","exp":"` + exp + `"}`,
		"exp with a fraction":     `{"aud":"sample-demo/3f9a1c","exp":1796342400.5}`,
		"exp with an exponent":    `{"aud":"sample-demo/3f9a1c","exp":1.7963424e9}`,
		"exp negative":            `{"aud":"sample-demo/3f9a1c","exp":-1}`,
		"exp null":                `{"aud":"sample-demo/3f9a1c","exp":null}`,
		"exp missing":             `{"aud":"sample-demo/3f9a1c"}`,
		"aud missing":             `{"exp":` + exp + `}`,
		"aud null":                `{"aud":null,"exp":` + exp + `}`,
		"aud a number":            `{"aud":3,"exp":` + exp + `}`,
		"aud a list":              `{"aud":["sample-demo/3f9a1c"],"exp":` + exp + `}`,
		"not an object":           `[1,2]`,
		"not JSON":                `aud=sample-demo/3f9a1c`,
		"empty":                   ``,
		"data after the object":   `{"aud":"sample-demo/3f9a1c","exp":` + exp + `}{"aud":"x"}`,
		"text after the object":   `{"aud":"sample-demo/3f9a1c","exp":` + exp + `} x`,
		"exp too big to be exact": `{"aud":"sample-demo/3f9a1c","exp":99999999999999999999}`,
	}
	for name, p := range bad {
		if _, err := v.Link(sign(p), now); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestGoldenVectorCookie(t *testing.T) {
	v := goldenVerifier(t, goldenAud)
	if got := SessionCookie(goldenAccess, goldenExp); got != goldenCookie {
		t.Fatalf("the cookie for the vector is %s, the spec has %s", got, goldenCookie)
	}
	flip := func(s string) string { // one character of the mac
		i := len(s) - 1
		if s[i] == '0' {
			return s[:i] + "1"
		}
		return s[:i] + "0"
	}
	cases := []struct {
		name   string
		value  string
		access string
		clock  int64
		want   bool
	}{
		{"the cookie at the test clock", goldenCookie, goldenAccess, goldenClock, true},
		{"the cookie, last second", goldenCookie, goldenAccess, goldenExp - 1, true},
		{"expired cookie", goldenCookie, goldenAccess, goldenExp, false},
		{"expired long ago", goldenCookie, goldenAccess, goldenExp + 86400, false},
		{"altered mac", flip(goldenCookie), goldenAccess, goldenClock, false},
		{"another access token", goldenCookie, goldenAccess + "x", goldenClock, false},
		{"a later exp with the same mac", "1796342401" + goldenCookie[len("1796342400"):], goldenAccess, goldenClock, false},
		{"exp with a leading zero", "0" + goldenCookie, goldenAccess, goldenClock, false},
		{"exp with a plus", "+" + goldenCookie, goldenAccess, goldenClock, false},
		{"no dot", strings.ReplaceAll(goldenCookie, ".", ""), goldenAccess, goldenClock, false},
		{"empty", "", goldenAccess, goldenClock, false},
		{"only an exp", "1796342400.", goldenAccess, goldenClock, false},
		{"a mac in capitals", goldenCookie[:len("1796342400.")] + strings.ToUpper(goldenCookie[len("1796342400."):]), goldenAccess, goldenClock, false},
		{"the legacy cookie", cookieValue(goldenAccess), goldenAccess, goldenClock, false},
	}
	for _, c := range cases {
		exp, err := v.Session(c.access, c.value, at(c.clock))
		if c.want != (err == nil) || (c.want && exp != goldenExp) {
			t.Errorf("%s: exp %d, err %v, want accepted %v", c.name, exp, err, c.want)
		}
	}
}

// A key that Launchpad passes and the demo cannot use stops the demo: it never falls back to the
// legacy mode.
func TestAKeyThatCannotBeUsedIsAnError(t *testing.T) {
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	p384der, _ := x509.MarshalPKIXPublicKey(&p384.PublicKey)
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	rsader, _ := x509.MarshalPKIXPublicKey(&rsaKey.PublicKey)
	std := base64.StdEncoding.EncodeToString
	for name, key := range map[string]string{
		"empty":               "",
		"not base64":          "%%%not base64%%%",
		"base64url":           strings.NewReplacer("+", "-", "/", "_").Replace(goldenKey),
		"not a key":           std([]byte("hello")),
		"P-384":               std(p384der),
		"RSA":                 std(rsader),
		"a truncated key":     goldenKey[:60],
		"the key with a tail": std([]byte(goldenKey)),
	} {
		if _, err := NewLinkVerifier(key, goldenAud); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := NewLinkVerifier(goldenKey, ""); err == nil {
		t.Error("a verifier with no audience was made")
	}
	if _, err := NewLinkVerifier(" "+goldenKey+"\n", goldenAud); err != nil {
		t.Errorf("a key with white space around it: %v", err)
	}
}

// ---- the gate, in the two modes ----

func signedSvc(t *testing.T, clock *int64) *Service {
	t.Helper()
	v := goldenVerifier(t, goldenAud)
	return New(Options{DemoName: "d", Region: "us-east-1", Topic: "inventory_positions", Namespace: "ns",
		AccessToken: goldenAccess, WorkerToken: wtok, Links: v,
		Now: func() time.Time { return at(*clock) }})
}

func get(h http.Handler, path string, cookie string, hdr map[string]string) (*httptest.ResponseRecorder, *http.Cookie) {
	h2 := map[string]string{"CloudFront-Forwarded-Proto": "https"}
	for k, v := range hdr {
		h2[k] = v
	}
	if cookie != "" {
		h2["Cookie"] = CookieName + "=" + cookie
	}
	rec := do(h, "GET", path, h2, "")
	var c *http.Cookie
	for _, k := range rec.Result().Cookies() {
		if k.Name == CookieName {
			c = k
		}
	}
	return rec, c
}

func TestSignedModeOpensWithASignedLinkAndAnExpiringCookie(t *testing.T) {
	clock := int64(goldenClock)
	h := newHandler(t, signedSvc(t, &clock))

	rec, c := get(h, "/?access="+goldenToken+"&x=1", "", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?x=1" {
		t.Fatalf("%d %q", rec.Code, rec.Header().Get("Location"))
	}
	if c == nil || c.Value != goldenCookie || c.MaxAge != goldenExp-goldenClock || !c.HttpOnly || !c.Secure || c.Path != "/" || c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie %+v, want %s with Max-Age %d", c, goldenCookie, goldenExp-goldenClock)
	}
	if strings.Contains(c.Value, goldenAccess) {
		t.Error("the cookie holds the access token")
	}
	// The cookie opens the demo, until exp.
	if rec, _ := get(h, "/api/state", c.Value, nil); rec.Code != 200 {
		t.Fatalf("with the cookie: %d", rec.Code)
	}
	clock = goldenExp - 1
	if rec, _ := get(h, "/api/state", c.Value, nil); rec.Code != 200 {
		t.Fatalf("one second before exp: %d", rec.Code)
	}
	clock = goldenExp
	if rec, _ := get(h, "/api/state", c.Value, nil); rec.Code != 401 {
		t.Fatalf("at exp: %d", rec.Code)
	}
	// The same link is refused once it has expired, and the page says what to do.
	rec, c2 := get(h, "/?access="+goldenToken, "", nil)
	if rec.Code != 401 || c2 != nil || !strings.Contains(rec.Body.String(), "open the demo from Launchpad again") {
		t.Fatalf("an expired link: %d %q cookie %v", rec.Code, rec.Body.String(), c2)
	}
}

func TestSignedModeRefusesTheRawTokenAndTheLegacyCookie(t *testing.T) {
	clock := int64(goldenClock)
	h := newHandler(t, signedSvc(t, &clock))
	for _, path := range []string{"/?access=" + goldenAccess, "/?access=" + goldenAccess + "&x=1", "/?access=v1.a.b", "/?access="} {
		rec, c := get(h, path, "", nil)
		if rec.Code != 401 || c != nil {
			t.Errorf("%s: %d, cookie %v", path, rec.Code, c)
		}
	}
	// The cookie the legacy mode gives is not one in the signed mode, nor is a hand-made one.
	for _, v := range []string{cookieValue(goldenAccess), "9999999999." + sessionMAC("another token", "9999999999"), "x"} {
		if rec, _ := get(h, "/api/state", v, nil); rec.Code != 401 {
			t.Errorf("cookie %q: %d", v, rec.Code)
		}
	}
	// A link for another instance of the demo is refused.
	other, _ := NewLinkVerifier(goldenKey, goldenOtherAud)
	s := New(Options{AccessToken: goldenAccess, WorkerToken: wtok, Links: other, Now: func() time.Time { return at(goldenClock) }})
	if rec, _ := get(newHandler(t, s), "/?access="+goldenToken, "", nil); rec.Code != 401 {
		t.Errorf("a link for another instance: %d", rec.Code)
	}
	// A link is for a GET.
	rec := do(h, "POST", "/?access="+goldenToken, map[string]string{CSRFHeader: "1"}, "")
	if rec.Code == http.StatusSeeOther {
		t.Error("a POST with a link was given a cookie")
	}
	// Another path under the link keeps its place and drops only the access parameter.
	rec, _ = get(h, "/some/page?a=1&access="+goldenToken+"&b=2", "", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/some/page?a=1&b=2" {
		t.Errorf("%d %q", rec.Code, rec.Header().Get("Location"))
	}
}

// The state-changing header is still needed, in both modes, and /healthz and the heartbeat are
// not behind the cookie in either.
func TestSignedModeStillNeedsTheHeaderAndLeavesTheWorkersAlone(t *testing.T) {
	clock := int64(goldenClock)
	h := newHandler(t, signedSvc(t, &clock))
	if rec := do(h, "POST", "/api/events", map[string]string{"Cookie": CookieName + "=" + goldenCookie}, `{"rate":20}`); rec.Code != 403 {
		t.Errorf("no header: %d", rec.Code)
	}
	if rec := do(h, "POST", "/api/events", map[string]string{"Cookie": CookieName + "=" + goldenCookie, CSRFHeader: "1"}, `{"rate":20}`); rec.Code != 200 {
		t.Errorf("with the header: %d", rec.Code)
	}
	if rec := do(h, "GET", "/healthz", nil, ""); rec.Code != 200 {
		t.Errorf("healthz: %d", rec.Code)
	}
	// The worker token is not an access link, and the heartbeat is still refused through CloudFront.
	hb := map[string]string{"Authorization": "Bearer " + wtok}
	if rec := do(h, "POST", "/internal/heartbeat", hb, `{"id":"w1","role":"query"}`); rec.Code != 200 {
		t.Errorf("worker heartbeat: %d %s", rec.Code, rec.Body.String())
	}
	hb["CloudFront-Forwarded-Proto"] = "https"
	if rec := do(h, "POST", "/internal/heartbeat", hb, `{"id":"w1","role":"query"}`); rec.Code != 401 {
		t.Errorf("heartbeat through CloudFront: %d", rec.Code)
	}
	if rec, _ := get(h, "/?access="+wtok, "", nil); rec.Code != 401 {
		t.Errorf("the worker token as a link: %d", rec.Code)
	}
}

// What is in flight when the link expires ends then: the request's context has exp as its deadline.
func TestARequestEndsWhenTheLinkExpires(t *testing.T) {
	clock := int64(goldenClock)
	s := signedSvc(t, &clock)
	var deadline time.Time
	var has bool
	h := s.gate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deadline, has = r.Context().Deadline()
	}))
	do(h, "GET", "/", map[string]string{"Cookie": CookieName + "=" + goldenCookie}, "")
	if !has || deadline.Unix() != goldenExp {
		t.Fatalf("deadline %v (set %v), want exp %d", deadline, has, int64(goldenExp))
	}
	// Legacy sessions have no end of their own, as before.
	legacy, _, _, _ := newSvc(t)
	has = true
	h = legacy.gate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, has = r.Context().Deadline() }))
	do(h, "GET", "/", cookieHdr(), "")
	if has {
		t.Error("a legacy request has a deadline")
	}
}

// Without a key the demo is exactly what it was: the raw token in the link, and the same cookie.
func TestLegacyModeIsUnchanged(t *testing.T) {
	s, _, _, _ := newSvc(t)
	h := newHandler(t, s)
	rec, c := get(h, "/?access="+access, "", nil)
	if rec.Code != http.StatusSeeOther || c == nil || c.Value != cookieValue(access) || c.MaxAge != 7*24*3600 || c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("%d %+v", rec.Code, c)
	}
	if rec, _ := get(h, "/api/state", c.Value, nil); rec.Code != 200 {
		t.Fatalf("%d", rec.Code)
	}
	// A signed link is not the token: refused in the legacy mode too.
	if rec, c := get(h, "/?access="+goldenToken, "", nil); rec.Code != 401 || c != nil {
		t.Errorf("a signed link in the legacy mode: %d", rec.Code)
	}
	// And the text a person reads tells them where the link comes from.
	rec, _ = get(h, "/", "", nil)
	if rec.Code != 401 || !strings.Contains(rec.Body.String(), "carries its access token") {
		t.Errorf("%d %q", rec.Code, rec.Body.String())
	}
}

// exp is compared in whole seconds. As a Duration the distance to a far-off exp wraps: with the test
// clock, an exp of now + 18446744074 s times a billion nanoseconds is 0.29 s once it overflows, and
// the 24h cap would pass. No exp that far out may be accepted, whatever it wraps to.
func TestAnExpThatWrapsTheDurationIsRefused(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	v, err := NewLinkVerifier(base64.StdEncoding.EncodeToString(der), goldenAud)
	if err != nil {
		t.Fatal(err)
	}
	sign := func(exp int64) string {
		payload := `{"aud":"sample-demo/3f9a1c","exp":` + strconv.FormatInt(exp, 10) + `}`
		sum := sha256.Sum256([]byte(payload))
		sig, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		return "v1." + b64(payload) + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	now := at(goldenClock)
	for _, ahead := range []int64{
		18446744074,     // wraps to 0.29 s
		18446744073,     // wraps to a negative Duration
		36893488147,     // wraps to 0.58 s
		86400 + 300 + 1, // one second past the cap
		1 << 40, 1 << 50, 1 << 59,
		999999999999999999 - goldenClock, // the largest an 18-digit exp can be
	} {
		if exp, err := v.Link(sign(goldenClock+ahead), now); err == nil {
			t.Errorf("an exp %d s ahead was accepted (exp %d)", ahead, exp)
		}
	}
	// The edge is still the edge: 86400 + 300 ahead is allowed, one more is not.
	if _, err := v.Link(sign(goldenClock+86400+300), now); err != nil {
		t.Errorf("the cap itself: %v", err)
	}
}

// Go's base64 decoder skips a carriage return and a line feed, so a token with one in it decodes to
// the same bytes as the token without: a second spelling of one link. It is refused before it is
// decoded.
func TestATokenWithALineBreakIsRefused(t *testing.T) {
	v := goldenVerifier(t, goldenAud)
	if _, err := v.Link(goldenToken, at(goldenClock)); err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(goldenToken, ".")
	for name, tok := range map[string]string{
		"a line feed in the payload":     "v1." + parts[1][:10] + "\n" + parts[1][10:] + "." + parts[2],
		"a carriage return in the sig":   "v1." + parts[1] + "." + parts[2][:7] + "\r" + parts[2][7:],
		"a CR LF in the payload":         "v1." + parts[1][:20] + "\r\n" + parts[1][20:] + "." + parts[2],
		"a line feed at the end":         goldenToken + "\n",
		"a carriage return at the start": "\r" + goldenToken,
		"a line feed in the version":     "v\n1." + parts[1] + "." + parts[2],
	} {
		if _, err := v.Link(tok, at(goldenClock)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Through the gate, a link with a percent-encoded line break gets no cookie.
	clock := int64(goldenClock)
	h := newHandler(t, signedSvc(t, &clock))
	enc := "v1." + parts[1][:10] + "%0A" + parts[1][10:] + "." + parts[2]
	if rec, c := get(h, "/?access="+enc, "", nil); rec.Code != 401 || c != nil {
		t.Errorf("through the gate: %d, cookie %v", rec.Code, c)
	}
}

// A cookie is a session that Launchpad's link allowed, so it cannot reach further than a link may:
// whoever has the access token (an instance that was legacy, say) can compute the MAC of any exp,
// and an exp a year away must not be a session.
func TestACookieCannotOutliveWhatALinkMayBe(t *testing.T) {
	v := goldenVerifier(t, goldenAud)
	now := at(goldenClock)
	for _, ahead := range []int64{86400 + 300, 86400} {
		if _, err := v.Session(goldenAccess, SessionCookie(goldenAccess, goldenClock+ahead), now); err != nil {
			t.Errorf("%d s ahead: %v", ahead, err)
		}
	}
	for _, ahead := range []int64{86400 + 301, 7 * 86400, 365 * 86400, 18446744074, 1 << 50, 999999999999999999 - goldenClock} {
		if _, err := v.Session(goldenAccess, SessionCookie(goldenAccess, goldenClock+ahead), now); err == nil {
			t.Errorf("a cookie %d s ahead was accepted", ahead)
		}
	}
	// And at the gate: a request with such a cookie is a 401, MAC and all.
	clock := int64(goldenClock)
	h := newHandler(t, signedSvc(t, &clock))
	if rec, _ := get(h, "/api/state", SessionCookie(goldenAccess, goldenClock+30*86400), nil); rec.Code != 401 {
		t.Errorf("a month-long cookie: %d", rec.Code)
	}
}

// With a valid link in the address, the link is verified first: a fresh cookie is set and the
// person is sent to the clean URL even when a valid cookie is already there, so a live link never
// stays in the address bar or the history. An invalid link does not take the cookie away.
func TestAValidLinkIsExchangedEvenWithAValidCookie(t *testing.T) {
	clock := int64(goldenClock)
	h := newHandler(t, signedSvc(t, &clock))

	rec, c := get(h, "/some/page?x=1&access="+goldenToken, goldenCookie, nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/some/page?x=1" {
		t.Fatalf("a valid link and a valid cookie: %d %q (the link must not be left in the address bar)", rec.Code, rec.Header().Get("Location"))
	}
	if c == nil || c.Value != goldenCookie || c.MaxAge != goldenExp-goldenClock {
		t.Errorf("a fresh cookie was not set: %+v", c)
	}
	// A link that is not valid (expired, junk, the raw token) leaves a valid cookie to serve the page.
	for name, tok := range map[string]string{"junk": "v1.a.b", "the raw token": goldenAccess, "the golden token, altered": withLastCharChanged(goldenToken), "empty": ""} {
		rec, c := get(h, "/api/state?access="+tok, goldenCookie, nil)
		if rec.Code != 200 || c != nil {
			t.Errorf("%s with a valid cookie: %d, cookie %v", name, rec.Code, c)
		}
	}
	clock = goldenExp + 1 // the link has expired, and so has the cookie
	if rec, _ := get(h, "/api/state?access="+goldenToken, goldenCookie, nil); rec.Code != 401 {
		t.Errorf("expired link and cookie: %d", rec.Code)
	}
	// A POST with a link is not an exchange, so the cookie rules apply as before.
	clock = goldenClock
	rec = do(h, "POST", "/api/events?access="+goldenToken, map[string]string{"Cookie": CookieName + "=" + goldenCookie, CSRFHeader: "1"}, `{"rate":20}`)
	if rec.Code != 200 {
		t.Errorf("a POST with a cookie and a stray link: %d", rec.Code)
	}
	// The legacy mode is as it was: a valid cookie is served (the raw token in the address is not checked).
	s, _, _, _ := newSvc(t)
	lh := newHandler(t, s)
	if rec, _ := get(lh, "/?access="+access, cookieValue(access), nil); rec.Code != 200 {
		t.Errorf("legacy, valid cookie and token: %d", rec.Code)
	}
}
