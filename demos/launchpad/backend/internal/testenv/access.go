package testenv

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
)

// SigningKeyID is the id of the fake access signing key.
const SigningKeyID = "access-key-1"

// SignCall is one call of Sign.
type SignCall struct {
	KeyID     string
	Message   []byte
	Type      kmstypes.MessageType
	Algorithm kmstypes.SigningAlgorithmSpec
}

// Signer is a fake of the KMS asymmetric key that signs access links. It signs as KMS does for
// ECDSA_SHA_256 with a RAW message: it hashes the message with SHA-256 and returns the ASN.1 DER
// signature. Its key is generated for each test, so no key is in the repository.
type Signer struct {
	Key   *ecdsa.PrivateKey
	KeyID string
	Err   error // returned by Sign and GetPublicKey when set

	mu    sync.Mutex
	calls []SignCall
	reads int
}

// NewSigner returns a Signer with a new P-256 key.
func NewSigner(t testing.TB) *Signer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &Signer{Key: key, KeyID: SigningKeyID}
}

func (s *Signer) Sign(_ context.Context, in *kms.SignInput, _ ...func(*kms.Options)) (*kms.SignOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Err != nil {
		return nil, s.Err
	}
	call := SignCall{Message: in.Message, Type: in.MessageType, Algorithm: in.SigningAlgorithm}
	if in.KeyId != nil {
		call.KeyID = *in.KeyId
	}
	s.calls = append(s.calls, call)
	if call.KeyID != s.KeyID {
		return nil, errors.New("NotFoundException: no such key")
	}
	if in.MessageType != kmstypes.MessageTypeRaw || in.SigningAlgorithm != kmstypes.SigningAlgorithmSpecEcdsaSha256 {
		return nil, errors.New("ValidationException: this fake signs only ECDSA_SHA_256 over a RAW message")
	}
	digest := sha256.Sum256(in.Message)
	sig, err := ecdsa.SignASN1(rand.Reader, s.Key, digest[:])
	if err != nil {
		return nil, err
	}
	return &kms.SignOutput{Signature: sig, KeyId: &call.KeyID, SigningAlgorithm: in.SigningAlgorithm}, nil
}

func (s *Signer) GetPublicKey(_ context.Context, in *kms.GetPublicKeyInput, _ ...func(*kms.Options)) (*kms.GetPublicKeyOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	if s.Err != nil {
		return nil, s.Err
	}
	if in.KeyId == nil || *in.KeyId != s.KeyID {
		return nil, errors.New("NotFoundException: no such key")
	}
	der, err := x509.MarshalPKIXPublicKey(&s.Key.PublicKey)
	if err != nil {
		return nil, err
	}
	return &kms.GetPublicKeyOutput{PublicKey: der, KeySpec: kmstypes.KeySpecEccNistP256, KeyUsage: kmstypes.KeyUsageTypeSignVerify}, nil
}

// Calls is every Sign call so far.
func (s *Signer) Calls() []SignCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]SignCall(nil), s.calls...)
}

// PublicKeyReads is how many times the public key was fetched.
func (s *Signer) PublicKeyReads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads
}

// PublicKey is the public key as the runner hands it to a demo: the standard base64, with padding, of the
// DER SubjectPublicKeyInfo.
func (s *Signer) PublicKey() string {
	der, err := x509.MarshalPKIXPublicKey(&s.Key.PublicKey)
	if err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(der)
}

// --- the reference verifier ------------------------------------------------

// A link is accepted for at most a day, and 5 minutes of clock skew more. It is a whole number of seconds, and it is
// compared with exp - now in seconds. A verifier must not turn exp into a time.Duration or multiply it by anything: an exp of
// 18 digits wraps int64 that way, and a link made to last for ever would pass.
const maxAhead int64 = 86400 + 300

// VerifyAccessToken is the reference verifier of docs/specs/001_design.md "What the gate does", for tests. It is
// what a demo's gate does with `?access=<token>` when its key is set. publicKey is the standard base64 of the DER
// public key, audience is the demo's own `<demo id>/<instance id>`, and now is the time in seconds. It returns
// the token's exp.
func VerifyAccessToken(token, audience string, now int64, publicKey string) (int64, error) {
	if len(token) > 512 {
		return 0, errors.New("the token is over 512 bytes")
	}
	// Go's base64 decoder skips a carriage return and a line feed, so a token with one in it would be a second
	// spelling of the same token. It is refused before anything is decoded.
	if strings.ContainsAny(token, "\r\n") {
		return 0, errors.New("the token has a line break in it")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != "v1" {
		return 0, errors.New("the token is not v1.<payload>.<signature>")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return 0, fmt.Errorf("the payload is not base64url without padding: %w", err)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return 0, fmt.Errorf("the signature is not base64url without padding: %w", err)
	}
	der, err := base64.StdEncoding.DecodeString(publicKey)
	if err != nil {
		return 0, fmt.Errorf("the public key is not base64: %w", err)
	}
	parsed, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return 0, fmt.Errorf("the public key does not parse: %w", err)
	}
	key, ok := parsed.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() {
		return 0, errors.New("the public key is not an ECDSA P-256 key")
	}
	digest := sha256.Sum256(payload) // the payload as it was sent, never re-encoded
	if !ecdsa.VerifyASN1(key, digest[:], sig) {
		return 0, errors.New("the signature does not verify")
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var claims struct {
		Aud json.RawMessage `json:"aud"`
		Exp json.RawMessage `json:"exp"`
	}
	if err := dec.Decode(&claims); err != nil {
		return 0, fmt.Errorf("the payload is not JSON: %w", err)
	}
	var aud string
	if err := json.Unmarshal(claims.Aud, &aud); err != nil {
		return 0, errors.New("aud is not a string")
	}
	exp, err := strconv.ParseInt(string(claims.Exp), 10, 64)
	if err != nil {
		return 0, errors.New("exp is not an integer")
	}
	if aud != audience {
		return 0, errors.New("the audience is another demo or instance")
	}
	if exp <= now {
		return 0, errors.New("the link has expired")
	}
	if exp-now > maxAhead { // whole seconds, never a Duration
		return 0, errors.New("the link expires further ahead than a link is allowed to")
	}
	return exp, nil
}

// SessionCookie is the value of a demo's session cookie in signed mode: `<exp>.<mac>`, where mac is the lower
// case hex of HMAC-SHA256 with the access token as the key, over "session:" and exp.
func SessionCookie(accessToken string, exp int64) string {
	mac := hmac.New(sha256.New, []byte(accessToken))
	mac.Write([]byte("session:" + strconv.FormatInt(exp, 10)))
	return strconv.FormatInt(exp, 10) + "." + hex.EncodeToString(mac.Sum(nil))
}

// VerifySessionCookie is what the gate does with the cookie on every request: it splits at the first dot,
// requires exp > now and exp - now <= 86400 + 300, in whole seconds, and compares the mac in constant time.
func VerifySessionCookie(value, accessToken string, now int64) error {
	expText, _, ok := strings.Cut(value, ".")
	if !ok {
		return errors.New("no dot in the cookie")
	}
	exp, err := strconv.ParseInt(expText, 10, 64)
	if err != nil {
		return errors.New("exp is not an integer")
	}
	if exp <= now {
		return errors.New("the session has expired")
	}
	if exp-now > maxAhead {
		return errors.New("the session expires further ahead than a session is allowed to")
	}
	want := SessionCookie(accessToken, exp)
	if subtle.ConstantTimeCompare([]byte(value), []byte(want)) != 1 {
		return errors.New("the cookie does not match")
	}
	return nil
}
