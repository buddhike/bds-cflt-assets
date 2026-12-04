// Package accesslink makes the expiring links that open a demo, and fetches the public key a demo verifies
// them with. See "Access links" in docs/specs/001_design.md.
//
// A link is `https://<host>/?access=<token>`. The token is `v1.<payload>.<signature>`, where the payload is
// the JSON {"aud":"<demo id>/<instance id>","exp":<unix seconds>} and the signature is an ECDSA P-256
// signature of its SHA-256, both in base64url without padding. KMS makes the signature, with a key the
// API may sign with and nothing else. A demo that was given the public key verifies it.
//
// This package only signs and reads the public key. The verifier is each demo's own code, and a
// reference copy of it for tests is in package testenv, with the golden vector of the design.
package accesslink

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"

	"launchpad/internal/services"
)

const (
	// Version is the literal first part of a token.
	Version = "v1"
	// Lifetime is how long a link lasts, in seconds. A link never lasts longer: Mint has no other value.
	Lifetime = 24 * 60 * 60
	// MaxToken is the longest a token may be, in bytes.
	MaxToken = 512
)

// CallTimeout is how long one call to KMS may take, to sign or to read the public key. A request that waits
// on KMS longer than that gives up, so a stalled KMS cannot hold a function for its whole timeout.
var CallTimeout = 10 * time.Second

// Audience is what a link is for: the demo's directory name and the instance id. The default instance
// is `<demo id>/default`.
func Audience(demo, instance string) string {
	if instance == "" {
		instance = "default"
	}
	return demo + "/" + instance
}

// Payload is the JSON a link signs, as compact JSON with aud first. A verifier does not depend on the
// order or the spacing, and this is the form the golden vector has.
func Payload(aud string, exp int64) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(aud) // a string always encodes
	quoted := bytes.TrimRight(b.Bytes(), "\n")
	return []byte(fmt.Sprintf(`{"aud":%s,"exp":%d}`, quoted, exp))
}

// Token is the three parts, joined: version, payload and signature. It assumes the signature is
// the DER ECDSA-Sig-Value that KMS makes.
func Token(payload, signature []byte) string {
	return Version + "." + base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(signature)
}

// Mint signs a link for the audience that is valid for Lifetime seconds from now. Every call makes a new
// token. The error never holds the token or what KMS answered.
func Mint(ctx context.Context, signer services.Signer, keyID, demo, instance string, now int64) (string, error) {
	if keyID == "" {
		return "", errors.New("no access signing key is set")
	}
	payload := Payload(Audience(demo, instance), now+Lifetime)
	ctx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	out, err := signer.Sign(ctx, &kms.SignInput{
		KeyId:            &keyID,
		Message:          payload,
		MessageType:      kmstypes.MessageTypeRaw,
		SigningAlgorithm: kmstypes.SigningAlgorithmSpecEcdsaSha256,
	})
	if err != nil {
		return "", fmt.Errorf("sign the link: %w", err)
	}
	// KMS answers with a DER ECDSA-Sig-Value. A demo refuses anything else, so check before it is sent.
	var sig struct{ R, S *big.Int }
	if rest, err := asn1.Unmarshal(out.Signature, &sig); err != nil || len(rest) != 0 || sig.R == nil || sig.S == nil {
		return "", errors.New("the signature KMS made is not a DER ECDSA signature")
	}
	token := Token(payload, out.Signature)
	if len(token) > MaxToken {
		return "", fmt.Errorf("the token is %d bytes, over the limit of %d", len(token), MaxToken)
	}
	return token, nil
}

// PublicKey is what the runner gives a demo: the standard base64, with padding, of the DER
// SubjectPublicKeyInfo of the signing key. It is not a secret.
//
// It checks that the key is an ECDSA P-256 key, so that a demo is never started with a key it cannot parse,
// which the design says it refuses to run with.
func PublicKey(ctx context.Context, signer services.Signer, keyID string) (string, error) {
	if keyID == "" {
		return "", errors.New("no access signing key is set")
	}
	ctx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	out, err := signer.GetPublicKey(ctx, &kms.GetPublicKeyInput{KeyId: &keyID})
	if err != nil {
		return "", fmt.Errorf("read the public key: %w", err)
	}
	parsed, err := x509.ParsePKIXPublicKey(out.PublicKey)
	if err != nil {
		return "", fmt.Errorf("the public key does not parse: %w", err)
	}
	if key, ok := parsed.(*ecdsa.PublicKey); !ok || key.Curve != elliptic.P256() {
		return "", errors.New("the access signing key is not an ECDSA P-256 key")
	}
	return base64.StdEncoding.EncodeToString(out.PublicKey), nil
}

// KeyCache keeps the public key of each signing key for the life of the process. The key of
// a KMS key never changes, and a runner container is reused for many runs.
//
// The lock is not held while KMS is called, so a slow read of one key does not hold up the use of another that is
// kept. Requests for a key that is being read wait for that read, in the way of singleflight, and each gives up
// when its own context ends.
type KeyCache struct {
	mu       sync.Mutex
	keys     map[string]string
	inflight map[string]*read
}

// read is a read of a public key that is under way.
type read struct {
	done chan struct{}
	key  string
	err  error
}

// Get is the public key, read from KMS the first time and kept after that. A failure is not kept.
func (c *KeyCache) Get(ctx context.Context, signer services.Signer, keyID string) (string, error) {
	c.mu.Lock()
	if key, ok := c.keys[keyID]; ok {
		c.mu.Unlock()
		return key, nil
	}
	if r, ok := c.inflight[keyID]; ok {
		c.mu.Unlock()
		select {
		case <-r.done:
			return r.key, r.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	r := &read{done: make(chan struct{})}
	if c.inflight == nil {
		c.inflight = map[string]*read{}
	}
	c.inflight[keyID] = r
	c.mu.Unlock()

	r.key, r.err = PublicKey(ctx, signer, keyID)

	c.mu.Lock()
	delete(c.inflight, keyID)
	if r.err == nil {
		if c.keys == nil {
			c.keys = map[string]string{}
		}
		c.keys[keyID] = r.key
	}
	c.mu.Unlock()
	close(r.done)
	return r.key, r.err
}
