package accesslink_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"

	"launchpad/internal/accesslink"
	"launchpad/internal/testenv"
)

var ctx = context.Background()

// The cases of the golden vector table in the design. The reference verifier is held to them, and
// so is each demo's own verifier. Launchpad's signer is held to them through the verifier.
func TestTheGoldenVectorIsAcceptedAndRefusedAsTheDesignSays(t *testing.T) {
	const exp = testenv.GoldenExp
	token := testenv.GoldenToken
	parts := strings.Split(token, ".")
	altered := func(s string) string { // change the last character
		last := s[len(s)-1]
		repl := byte('A')
		if last == 'A' {
			repl = 'B'
		}
		return s[:len(s)-1] + string(repl)
	}
	otherPayload := base64.RawURLEncoding.EncodeToString([]byte(`{"aud":"sample-demo/000000","exp":1796342400}`))

	cases := []struct {
		name     string
		token    string
		audience string
		now      int64
		accepted bool
	}{
		{"valid", token, "sample-demo/3f9a1c", testenv.GoldenClock, true},
		{"valid, last second", token, "sample-demo/3f9a1c", exp - 1, true},
		{"valid, at the cap", token, "sample-demo/3f9a1c", exp - 86700, true},
		{"wrong instance", token, "sample-demo/000000", testenv.GoldenClock, false},
		{"wrong demo", token, "other-demo/3f9a1c", testenv.GoldenClock, false},
		{"expired at exp", token, "sample-demo/3f9a1c", exp, false},
		{"expired later", token, "sample-demo/3f9a1c", exp + 3600, false},
		{"too far out", token, "sample-demo/3f9a1c", exp - 86701, false},
		{"altered signature", strings.Join([]string{parts[0], parts[1], altered(parts[2])}, "."), "sample-demo/3f9a1c", testenv.GoldenClock, false},
		{"altered payload", strings.Join([]string{parts[0], otherPayload, parts[2]}, "."), "sample-demo/000000", testenv.GoldenClock, false},
		{"wrong version", "v2." + parts[1] + "." + parts[2], "sample-demo/3f9a1c", testenv.GoldenClock, false},
		{"padding on the payload", parts[0] + "." + parts[1] + "==." + parts[2], "sample-demo/3f9a1c", testenv.GoldenClock, false},
		{"padding on the signature", parts[0] + "." + parts[1] + "." + parts[2] + "=", "sample-demo/3f9a1c", testenv.GoldenClock, false},
		{"the raw access token", testenv.GoldenAccessToken, "sample-demo/3f9a1c", testenv.GoldenClock, false},
		{"a line feed in the payload", parts[0] + "." + parts[1][:20] + "\n" + parts[1][20:] + "." + parts[2], "sample-demo/3f9a1c", testenv.GoldenClock, false},
		{"a carriage return in the signature", parts[0] + "." + parts[1] + "." + parts[2][:20] + "\r" + parts[2][20:], "sample-demo/3f9a1c", testenv.GoldenClock, false},
		{"a line feed at the end", token + "\n", "sample-demo/3f9a1c", testenv.GoldenClock, false},
		{"a carriage return and line feed in the middle", parts[0] + "." + parts[1] + "\r\n." + parts[2], "sample-demo/3f9a1c", testenv.GoldenClock, false},
		{"empty", "", "sample-demo/3f9a1c", testenv.GoldenClock, false},
		{"four parts", token + ".x", "sample-demo/3f9a1c", testenv.GoldenClock, false},
		{"too long", token + strings.Repeat("A", 512), "sample-demo/3f9a1c", testenv.GoldenClock, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := testenv.VerifyAccessToken(c.token, c.audience, c.now, testenv.GoldenPublicKey)
			if c.accepted && (err != nil || got != exp) {
				t.Fatalf("refused: %v (exp %d)", err, got)
			}
			if !c.accepted && err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestWhyALineBreakIsRefusedBeforeDecoding(t *testing.T) {
	// The premise: Go's decoder skips the line breaks, so without the check a token with one would verify as the
	// same token. This is what a demo that decodes first would accept, and the design says to refuse.
	parts := strings.Split(testenv.GoldenToken, ".")
	for _, spelled := range []string{parts[1][:10] + "\n" + parts[1][10:], parts[1][:10] + "\r\n" + parts[1][10:]} {
		got, err := base64.RawURLEncoding.DecodeString(spelled)
		want, _ := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil || string(got) != string(want) {
			t.Fatalf("the decoder no longer skips line breaks: %q, %v", got, err)
		}
	}
	if _, err := testenv.VerifyAccessToken(parts[0]+"."+parts[1][:10]+"\n"+parts[1][10:]+"."+parts[2], testenv.GoldenAudience, testenv.GoldenClock, testenv.GoldenPublicKey); err == nil {
		t.Fatal("a second spelling of the golden token was accepted")
	}
}

// signed makes a token over any payload with the fake signer's key, as a demo's test can with a key of its own.
func signed(t *testing.T, env *testenv.Env, payload string) string {
	t.Helper()
	out, err := env.Signer.Sign(ctx, &kms.SignInput{
		KeyId: aws.String(testenv.SigningKeyID), Message: []byte(payload),
		MessageType: kmstypes.MessageTypeRaw, SigningAlgorithm: kmstypes.SigningAlgorithmSpecEcdsaSha256,
	})
	if err != nil {
		t.Fatal(err)
	}
	return accesslink.Token([]byte(payload), out.Signature)
}

func TestTheCapIsCountedInWholeSecondsSoNoExpWrapsIt(t *testing.T) {
	env := testenv.New(t)
	pub := env.Signer.PublicKey()
	const now = int64(testenv.GoldenClock)
	cases := []struct {
		name     string
		exp      string
		accepted bool
	}{
		{"at the cap", fmt.Sprint(now + 86700), true},
		{"one second over the cap", fmt.Sprint(now + 86701), false},
		{"an 18 digit exp", "999999999999999999", false},
		{"the largest int64", "9223372036854775807", false},
		{"one more than that", "9223372036854775808", false},
		{"an exp whose nanoseconds wrap int64", "9223372037", false}, // times 1e9 it is negative as a Duration
		{"a negative exp", "-1", false},
		{"a zero exp", "0", false},
		{"a fraction", "1796342400.5", false},
		{"an exponent", "1.7963424e9", false},
		{"a string", `"1796342400"`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			token := signed(t, env, `{"aud":"sample-demo/3f9a1c","exp":`+c.exp+`}`)
			_, err := testenv.VerifyAccessToken(token, testenv.GoldenAudience, now, pub)
			if c.accepted != (err == nil) {
				t.Fatalf("accepted %v: %v", c.accepted, err)
			}
		})
	}
}

func TestTheCookieIsRefusedWhenItIsFurtherOutThanALinkMayBe(t *testing.T) {
	const now = int64(testenv.GoldenClock)
	for _, c := range []struct {
		name     string
		exp      int64
		accepted bool
	}{
		{"at the cap", now + 86700, true},
		{"one second over", now + 86701, false},
		{"a huge exp", 999999999999999999, false},
		{"the largest int64", 9223372036854775807, false},
	} {
		err := testenv.VerifySessionCookie(testenv.SessionCookie(testenv.GoldenAccessToken, c.exp), testenv.GoldenAccessToken, now)
		if c.accepted != (err == nil) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestTheGoldenCookieIsAcceptedUntilExpAndNotAfter(t *testing.T) {
	cases := []struct {
		name     string
		cookie   string
		now      int64
		accepted bool
	}{
		{"cookie at the test clock", testenv.GoldenCookie, testenv.GoldenClock, true},
		{"expired cookie", testenv.GoldenCookie, testenv.GoldenExp, false},
		{"altered cookie", testenv.GoldenCookie[:len(testenv.GoldenCookie)-1] + "0", testenv.GoldenClock, false},
		{"another exp with the same mac", "1796342401" + testenv.GoldenCookie[strings.Index(testenv.GoldenCookie, "."):], testenv.GoldenClock, false},
		{"no dot", "1796342400", testenv.GoldenClock, false},
	}
	for _, c := range cases {
		err := testenv.VerifySessionCookie(c.cookie, testenv.GoldenAccessToken, c.now)
		if c.accepted != (err == nil) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if got := testenv.SessionCookie(testenv.GoldenAccessToken, testenv.GoldenExp); got != testenv.GoldenCookie {
		t.Errorf("the reference cookie is %q, want the golden one", got)
	}
}

func TestTheEncoderMakesExactlyTheGoldenPayloadAndTokenBody(t *testing.T) {
	payload := accesslink.Payload(testenv.GoldenAudience, testenv.GoldenExp)
	if string(payload) != testenv.GoldenPayload {
		t.Fatalf("payload %s, want %s", payload, testenv.GoldenPayload)
	}
	// The golden signature, wrapped as the signer wraps one, is the golden token.
	golden := strings.Split(testenv.GoldenToken, ".")
	sig, err := base64.RawURLEncoding.DecodeString(golden[2])
	if err != nil {
		t.Fatal(err)
	}
	if got := accesslink.Token(payload, sig); got != testenv.GoldenToken {
		t.Fatalf("token %s, want %s", got, testenv.GoldenToken)
	}
	if got := accesslink.Audience("sample-demo", "3f9a1c"); got != testenv.GoldenAudience {
		t.Fatalf("audience %q", got)
	}
	if got := accesslink.Audience("sample-demo", ""); got != "sample-demo/default" {
		t.Fatalf("audience of the default instance %q", got)
	}
}

func TestThePayloadIsAlwaysValidCompactJSONWithTheAudienceFirst(t *testing.T) {
	for _, aud := range []string{"a/b", `we"ird/\x`, "<script>/&", "ünï/cødé"} {
		payload := accesslink.Payload(aud, 12345)
		var decoded struct {
			Aud string `json:"aud"`
			Exp int64  `json:"exp"`
		}
		if err := json.Unmarshal(payload, &decoded); err != nil || decoded.Aud != aud || decoded.Exp != 12345 {
			t.Errorf("%q: %s, %v", aud, payload, err)
		}
		if !strings.HasPrefix(string(payload), `{"aud":`) || strings.ContainsAny(string(payload), " \n") && !strings.Contains(aud, " ") {
			t.Errorf("not compact, or aud is not first: %s", payload)
		}
	}
}

func mint(t *testing.T, env *testenv.Env, demo, instance string) string {
	t.Helper()
	token, err := accesslink.Mint(ctx, env.Signer, testenv.SigningKeyID, demo, instance, env.Now())
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestALinkSignedThroughKMSIsAcceptedByTheReferenceVerifierForItsOwnAudienceOnly(t *testing.T) {
	env := testenv.New(t)
	token := mint(t, env, "sample-demo", "3f9a1c")
	pub := env.Signer.PublicKey()
	now := env.Now()

	exp, err := testenv.VerifyAccessToken(token, "sample-demo/3f9a1c", now, pub)
	if err != nil || exp != now+86400 {
		t.Fatalf("exp %d, %v; want %d", exp, err, now+86400)
	}
	for _, other := range []string{"sample-demo/000000", "other-demo/3f9a1c", "sample-demo/default"} {
		if _, err := testenv.VerifyAccessToken(token, other, now, pub); err == nil {
			t.Errorf("accepted for %s", other)
		}
	}
	if _, err := testenv.VerifyAccessToken(token, "sample-demo/3f9a1c", now, testenv.GoldenPublicKey); err == nil {
		t.Error("accepted under another key")
	}
}

func TestALinkExpiresAtExactly24HoursAndNeverFurtherOut(t *testing.T) {
	env := testenv.New(t)
	token := mint(t, env, "d", "default")
	now := env.Now()
	pub := env.Signer.PublicKey()
	exp, err := testenv.VerifyAccessToken(token, "d/default", now, pub)
	if err != nil || exp-now != 86400 {
		t.Fatalf("exp is %d s ahead, %v", exp-now, err)
	}
	if _, err := testenv.VerifyAccessToken(token, "d/default", now+86399, pub); err != nil {
		t.Errorf("refused a second before it expires: %v", err)
	}
	if _, err := testenv.VerifyAccessToken(token, "d/default", now+86400, pub); err == nil {
		t.Error("accepted at expiry")
	}
	// The verifier's cap is 24 hours and 5 minutes, so a link that was made for longer would not pass at the
	// time it was made. Minting has no way to ask for longer, and the link is within the cap at every clock.
	for _, at := range []int64{now, now + 1, now + 3600, now + 86399} {
		if exp-at > 86400 {
			t.Errorf("at %d the link is %d s from expiry", at, exp-at)
		}
	}
	env.Advance(3600 * 1e9)
	later := mint(t, env, "d", "default")
	laterExp, _ := testenv.VerifyAccessToken(later, "d/default", env.Now(), pub)
	if laterExp-env.Now() != 86400 {
		t.Errorf("a link made later has %d s", laterExp-env.Now())
	}
}

func TestTheKMSCallIsEcdsaSha256OverARawMessageOnTheNamedKey(t *testing.T) {
	env := testenv.New(t)
	token := mint(t, env, "sample-demo", "3f9a1c")
	calls := env.Signer.Calls()
	if len(calls) != 1 {
		t.Fatalf("%d calls", len(calls))
	}
	c := calls[0]
	if c.KeyID != testenv.SigningKeyID || c.Type != kmstypes.MessageTypeRaw || c.Algorithm != kmstypes.SigningAlgorithmSpecEcdsaSha256 {
		t.Fatalf("call %+v", c)
	}
	if want := accesslink.Payload("sample-demo/3f9a1c", env.Now()+86400); string(c.Message) != string(want) {
		t.Fatalf("signed %s, want %s", c.Message, want)
	}
	if len(token) > accesslink.MaxToken {
		t.Fatalf("token is %d bytes", len(token))
	}
}

func TestEveryLinkIsNew(t *testing.T) {
	env := testenv.New(t)
	a, b := mint(t, env, "d", "default"), mint(t, env, "d", "default")
	if a == b {
		t.Fatal("two links are the same: a signature is made each time")
	}
}

type badSigner struct {
	sig []byte
	err error
}

func (b badSigner) Sign(context.Context, *kms.SignInput, ...func(*kms.Options)) (*kms.SignOutput, error) {
	return &kms.SignOutput{Signature: b.sig}, b.err
}
func (badSigner) GetPublicKey(context.Context, *kms.GetPublicKeyInput, ...func(*kms.Options)) (*kms.GetPublicKeyOutput, error) {
	return nil, errors.New("not used")
}

func TestASigningFailureOrAMalformedSignatureMakesNoLink(t *testing.T) {
	for name, s := range map[string]badSigner{
		"kms fails":          {err: errors.New("KMSInternalException: secret detail")},
		"not DER":            {sig: []byte("not a signature")},
		"trailing bytes":     {sig: append(derOf(t), 0)},
		"an empty signature": {sig: nil},
		"a raw 64 byte r||s": {sig: make([]byte, 64)},
	} {
		token, err := accesslink.Mint(ctx, s, "k", "d", "default", 100)
		if err == nil || token != "" {
			t.Errorf("%s: token %q, error %v", name, token, err)
		}
	}
	if _, err := accesslink.Mint(ctx, badSigner{}, "", "d", "default", 100); err == nil {
		t.Error("a link was made with no key id")
	}
}

func derOf(t *testing.T) []byte {
	t.Helper()
	env := testenv.New(t)
	token := mint(t, env, "d", "default")
	sig, err := base64.RawURLEncoding.DecodeString(strings.Split(token, ".")[2])
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

func TestThePublicKeyIsStandardBase64OfTheDERKeyAndIsReadOncePerProcess(t *testing.T) {
	env := testenv.New(t)
	cache := &accesslink.KeyCache{}
	first, err := cache.Get(ctx, env.Signer, testenv.SigningKeyID)
	if err != nil {
		t.Fatal(err)
	}
	if first != env.Signer.PublicKey() {
		t.Fatalf("key %q", first)
	}
	der, err := base64.StdEncoding.DecodeString(first)
	if err != nil {
		t.Fatalf("not standard base64 with padding: %v", err)
	}
	if _, err := x509.ParsePKIXPublicKey(der); err != nil {
		t.Fatalf("not a SubjectPublicKeyInfo: %v", err)
	}
	again, _ := cache.Get(ctx, env.Signer, testenv.SigningKeyID)
	if again != first || env.Signer.PublicKeyReads() != 1 {
		t.Fatalf("%d reads of KMS for two uses", env.Signer.PublicKeyReads())
	}
}

func TestAFailureToReadThePublicKeyIsNotRemembered(t *testing.T) {
	env := testenv.New(t)
	cache := &accesslink.KeyCache{}
	env.Signer.Err = errors.New("ThrottlingException")
	if _, err := cache.Get(ctx, env.Signer, testenv.SigningKeyID); err == nil {
		t.Fatal("no error")
	}
	env.Signer.Err = nil
	if key, err := cache.Get(ctx, env.Signer, testenv.SigningKeyID); err != nil || key == "" {
		t.Fatalf("%q, %v", key, err)
	}
	if _, err := cache.Get(ctx, env.Signer, ""); err == nil {
		t.Fatal("a key with no id was read")
	}
}

type rsaSigner struct{ der []byte }

func (rsaSigner) Sign(context.Context, *kms.SignInput, ...func(*kms.Options)) (*kms.SignOutput, error) {
	return nil, errors.New("not used")
}
func (r rsaSigner) GetPublicKey(context.Context, *kms.GetPublicKeyInput, ...func(*kms.Options)) (*kms.GetPublicKeyOutput, error) {
	return &kms.GetPublicKeyOutput{PublicKey: r.der}, nil
}

func TestAKeyThatIsNotP256IsRefusedSoNoDemoStartsWithOneItCannotParse(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKIXPublicKey(&rsaKey.PublicKey)
	for name, s := range map[string]rsaSigner{"RSA": {der}, "garbage": {[]byte("nope")}} {
		if _, err := accesslink.PublicKey(ctx, s, "k"); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// --- slow KMS ------------------------------------------------------------------------------------------

// hangingSigner never answers until the call's context ends, as a KMS that has stalled.
type hangingSigner struct{}

func (hangingSigner) Sign(ctx context.Context, _ *kms.SignInput, _ ...func(*kms.Options)) (*kms.SignOutput, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (hangingSigner) GetPublicKey(ctx context.Context, _ *kms.GetPublicKeyInput, _ ...func(*kms.Options)) (*kms.GetPublicKeyOutput, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func shortCalls(t *testing.T) {
	t.Helper()
	old := accesslink.CallTimeout
	accesslink.CallTimeout = 50 * time.Millisecond
	t.Cleanup(func() { accesslink.CallTimeout = old })
}

func TestTheCallTimeoutIsTenSeconds(t *testing.T) {
	if accesslink.CallTimeout != 10*time.Second {
		t.Fatalf("%s", accesslink.CallTimeout)
	}
}

func TestASignerThatStallsIsGivenUpOnAtTheCallTimeoutWhateverTheCallersContext(t *testing.T) {
	shortCalls(t)
	began := time.Now()
	token, err := accesslink.Mint(context.Background(), hangingSigner{}, "k", "d", "default", 100)
	if err == nil || token != "" || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("token %q, error %v", token, err)
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Fatalf("took %s with a 50ms limit", took)
	}
	if _, err := accesslink.PublicKey(context.Background(), hangingSigner{}, "k"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a stalled public key read: %v", err)
	}
}

// slowKeys is a Signer whose public key read waits for release, and counts the reads.
type slowKeys struct {
	*testenv.Signer
	mu      sync.Mutex
	reads   map[string]int
	release chan struct{}
	started chan string
}

func (s *slowKeys) GetPublicKey(ctx context.Context, in *kms.GetPublicKeyInput, opts ...func(*kms.Options)) (*kms.GetPublicKeyOutput, error) {
	id := *in.KeyId
	s.mu.Lock()
	s.reads[id]++
	s.mu.Unlock()
	if id == "slow" {
		s.started <- id
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		in = &kms.GetPublicKeyInput{KeyId: &s.KeyID}
	}
	return s.Signer.GetPublicKey(ctx, in, opts...)
}

func TestASlowReadOfOneKeyDoesNotHoldUpAKeyThatIsKept(t *testing.T) {
	env := testenv.New(t)
	signer := &slowKeys{Signer: env.Signer, reads: map[string]int{}, release: make(chan struct{}), started: make(chan string, 4)}
	cache := &accesslink.KeyCache{}
	if _, err := cache.Get(ctx, signer, testenv.SigningKeyID); err != nil {
		t.Fatal(err)
	}
	slow := make(chan error, 1)
	go func() {
		_, err := cache.Get(ctx, signer, "slow")
		slow <- err
	}()
	<-signer.started // the slow read is under way, and holds nothing the next call needs

	answered := make(chan string, 1)
	go func() {
		key, _ := cache.Get(ctx, signer, testenv.SigningKeyID)
		answered <- key
	}()
	select {
	case key := <-answered:
		if key != env.Signer.PublicKey() {
			t.Fatalf("key %q", key)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a kept key waited for a read of another key: the lock is held across the KMS call")
	}
	close(signer.release)
	if err := <-slow; err != nil {
		t.Fatal(err)
	}
}

func TestRequestsForAKeyThatIsBeingReadWaitForThatOneRead(t *testing.T) {
	env := testenv.New(t)
	signer := &slowKeys{Signer: env.Signer, reads: map[string]int{}, release: make(chan struct{}), started: make(chan string, 8)}
	cache := &accesslink.KeyCache{}
	const callers = 6
	results := make(chan string, callers)
	for range callers {
		go func() {
			key, err := cache.Get(ctx, signer, "slow")
			if err != nil {
				t.Error(err)
			}
			results <- key
		}()
	}
	<-signer.started
	time.Sleep(50 * time.Millisecond) // let the others queue behind it
	close(signer.release)
	for range callers {
		if key := <-results; key != env.Signer.PublicKey() {
			t.Fatalf("key %q", key)
		}
	}
	signer.mu.Lock()
	defer signer.mu.Unlock()
	if signer.reads["slow"] != 1 {
		t.Fatalf("%d reads of KMS for %d requests at the same moment", signer.reads["slow"], callers)
	}
}

func TestAWaiterGivesUpWhenItsOwnContextEndsAndAFailedReadIsNotKept(t *testing.T) {
	env := testenv.New(t)
	signer := &slowKeys{Signer: env.Signer, reads: map[string]int{}, release: make(chan struct{}), started: make(chan string, 8)}
	cache := &accesslink.KeyCache{}
	go cache.Get(ctx, signer, "slow")
	<-signer.started
	waiting, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := cache.Get(waiting, signer, "slow"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a waiter with a short context: %v", err)
	}
	close(signer.release)

	// A read that fails is not kept: the next request reads again.
	failing := testenv.New(t)
	failing.Signer.Err = errors.New("ThrottlingException")
	c2 := &accesslink.KeyCache{}
	if _, err := c2.Get(ctx, failing.Signer, testenv.SigningKeyID); err == nil {
		t.Fatal("no error")
	}
	failing.Signer.Err = nil
	if key, err := c2.Get(ctx, failing.Signer, testenv.SigningKeyID); err != nil || key == "" {
		t.Fatalf("%q, %v", key, err)
	}
}
