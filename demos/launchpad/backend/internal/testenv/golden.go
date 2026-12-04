package testenv

// The golden test vector of docs/specs/001_design.md ("Golden test vector"), copied from it.
// It was made with a throwaway P-256 key whose private key was discarded, so a test cannot sign
// anything with it. Every implementation of the access link, Launchpad's signer here and each
// demo's verifier, is tested against these, so that they cannot drift.
const (
	GoldenPublicKey   = "MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEGki3yJR4hjLadhpnXs8fNyGrt/GetNZUaR+WVkNVpBugNgaLlSKF1lcuUckO1fveCGvOJ7sa30WCabFjTiZNyQ=="
	GoldenAudience    = "sample-demo/3f9a1c"
	GoldenPayload     = `{"aud":"sample-demo/3f9a1c","exp":1796342400}`
	GoldenToken       = "v1.eyJhdWQiOiJzYW1wbGUtZGVtby8zZjlhMWMiLCJleHAiOjE3OTYzNDI0MDB9.MEYCIQD30X3IDR17uDUrf9CikcpxAgMS4GmDgtU5r37OV_eASAIhAPMszswCy5yrahS6uI464RAmFnyVm6quxXtfdnkzT9D0"
	GoldenAccessToken = "0123456789abcdefghijklmnopqrstuv"
	GoldenCookie      = "1796342400.4c1519f05431ef43eaa481208c8e33be1ff2948e9499552a5b776d38035f2811"
	GoldenExp         = 1796342400
	GoldenClock       = 1796256060
)
