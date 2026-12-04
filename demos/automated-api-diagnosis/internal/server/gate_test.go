package server

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// signedServer is the app with signed links on: the public key of the golden vector, its
// audience and access token, and a clock that stands still at the vector's test clock.
func signedServer(t *testing.T) (*Service, *httptest.Server, *time.Time) {
	t.Helper()
	env := fullEnv()
	env["APIDIAG_ACCESS_TOKEN"] = goldenAccessToken
	env["APIDIAG_ACCESS_PUBLIC_KEY"] = goldenPublicKey
	env["APIDIAG_LAUNCHPAD_AUD"] = goldenAud
	cfg, err := LoadConfig(getenv(env))
	if err != nil {
		t.Fatal(err)
	}
	svc, _, _ := newService(t, cfg)
	clock := time.Unix(goldenClock, 0)
	svc.now = func() time.Time { return clock }
	svc.Start(context.Background())
	ts := httptest.NewServer(svc.Handler(testAssets))
	t.Cleanup(ts.Close)
	return svc, ts, &clock
}

func noRedirect() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func sessionCookie(res *http.Response) *http.Cookie {
	for _, c := range res.Cookies() {
		if c.Name == CookieName {
			return c
		}
	}
	return nil
}

func getWith(t *testing.T, ts *httptest.Server, path, cookie string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("GET", ts.URL+path, nil)
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: CookieName, Value: cookie})
	}
	res, err := noRedirect().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res
}

func TestASignedLinkBecomesACookieThatEndsWithTheLink(t *testing.T) {
	_, ts, _ := signedServer(t)
	res := getWith(t, ts, "/?access="+goldenToken+"&keep=1", "")
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/?keep=1" {
		t.Fatalf("%d, redirected to %q: the link must go and the rest stay", res.StatusCode, res.Header.Get("Location"))
	}
	c := sessionCookie(res)
	if c == nil {
		t.Fatal("no cookie")
	}
	if c.Value != goldenCookie {
		t.Errorf("cookie %q, want the golden %q", c.Value, goldenCookie)
	}
	if c.MaxAge != int(goldenExp-goldenClock) {
		t.Errorf("Max-Age %d, want exp - now = %d", c.MaxAge, goldenExp-goldenClock)
	}
	if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" {
		t.Errorf("cookie attributes: %+v", c)
	}
	if strings.Contains(c.Value, goldenAccessToken) || strings.Contains(res.Header.Get("Location"), "v1.") {
		t.Error("the access token or the link leaked into the cookie or the address")
	}
	if got := getWith(t, ts, "/api/state", c.Value); got.StatusCode != 200 {
		t.Errorf("the cookie does not open the app: %d", got.StatusCode)
	}
}

func TestInSignedModeTheRawAccessTokenIsRefused(t *testing.T) {
	_, ts, _ := signedServer(t)
	for _, link := range []string{goldenAccessToken, "v1." + goldenAccessToken + ".x", ""} {
		res := getWith(t, ts, "/?access="+link, "")
		if res.StatusCode != http.StatusUnauthorized || sessionCookie(res) != nil {
			t.Errorf("?access=%q answered %d with a cookie %v", link, res.StatusCode, sessionCookie(res))
		}
	}
	// Nor does the legacy cookie, which is a hash of the token, open a signed demo.
	if res := getWith(t, ts, "/api/state", cookieValue(goldenAccessToken)); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("the legacy cookie answered %d", res.StatusCode)
	}
	// And nothing is served without a session.
	for _, p := range []string{"/", "/api/state", "/api/resources", "/api/events"} {
		if res := getWith(t, ts, p, ""); res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s answered %d without a session", p, res.StatusCode)
		}
	}
	if res, err := http.Get(ts.URL + "/healthz"); err != nil || res.StatusCode != 200 {
		t.Errorf("healthz: %v %v", res, err)
	}
}

func TestASignedSessionIsCheckedOnEveryRequest(t *testing.T) {
	_, ts, clock := signedServer(t)
	if res := getWith(t, ts, "/api/state", goldenCookie); res.StatusCode != 200 {
		t.Fatalf("at the test clock: %d", res.StatusCode)
	}
	*clock = time.Unix(goldenExp-1, 0)
	if res := getWith(t, ts, "/api/state", goldenCookie); res.StatusCode != 200 {
		t.Fatalf("in the last second: %d", res.StatusCode)
	}
	*clock = time.Unix(goldenExp, 0)
	if res := getWith(t, ts, "/api/state", goldenCookie); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("at exp: %d, want 401", res.StatusCode)
	}
	*clock = time.Unix(goldenClock, 0)
	altered := goldenCookie[:len(goldenCookie)-1] + "0"
	if altered == goldenCookie {
		altered = goldenCookie[:len(goldenCookie)-1] + "1"
	}
	if res := getWith(t, ts, "/api/state", altered); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("an altered cookie: %d", res.StatusCode)
	}
}

func TestAnExpiredOrOtherAudienceLinkIsRefused(t *testing.T) {
	_, ts, clock := signedServer(t)
	*clock = time.Unix(goldenExp, 0)
	if res := getWith(t, ts, "/?access="+goldenToken, ""); res.StatusCode != http.StatusUnauthorized || sessionCookie(res) != nil {
		t.Errorf("an expired link: %d", res.StatusCode)
	}
	*clock = time.Unix(goldenExp-86701, 0)
	if res := getWith(t, ts, "/?access="+goldenToken, ""); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("a link too far out: %d", res.StatusCode)
	}
}

// A visitor whose session is alive who opens a newer link is given the newer expiry and sent
// on, rather than left with the link in the address bar.
func TestANewLinkOverAnOldSessionIsStillTaken(t *testing.T) {
	_, ts, _ := signedServer(t)
	res := getWith(t, ts, "/?access="+goldenToken, goldenCookie)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/" {
		t.Fatalf("%d %q", res.StatusCode, res.Header.Get("Location"))
	}
}

func TestSignedModeStillNeedsTheCSRFHeader(t *testing.T) {
	_, ts, _ := signedServer(t)
	req, _ := http.NewRequest("POST", ts.URL+"/api/simulation/stop", strings.NewReader("{}"))
	req.AddCookie(&http.Cookie{Name: CookieName, Value: goldenCookie})
	res, err := noRedirect().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("a POST with no header answered %d", res.StatusCode)
	}
}

// The event stream is opened inside a session and must end with it, saying why.
func TestTheEventStreamEndsWhenTheSessionDoes(t *testing.T) {
	_, ts, clock := signedServer(t)
	*clock = time.Unix(goldenExp-1, 900_000_000) // a tenth of a second before exp

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/events", nil)
	req.AddCookie(&http.Cookie{Name: CookieName, Value: goldenCookie})
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("status %d", res.StatusCode)
	}
	var lines []string
	sc := bufio.NewScanner(res.Body)
	for sc.Scan() { // returns when the server ends the stream
		lines = append(lines, sc.Text())
	}
	if ctx.Err() != nil {
		t.Fatal("the stream was still open after the session ended")
	}
	if !strings.Contains(strings.Join(lines, "\n"), "event: session:expired") {
		t.Errorf("the stream ended without saying why: %q", lines)
	}
}

// A legacy demo's stream has no end but the tab's: its cookie does not carry an expiry.
func TestALegacyStreamIsNotBoundByAnExpiry(t *testing.T) {
	svc, ts, _ := newServer(t)
	c := signedIn(t, ts, svc.cfg.AccessToken)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/events", nil)
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	_, _ = bufio.NewReader(res.Body).ReadString('\n')
	<-ctx.Done() // still open when the tab's own context gave up
}

// With no public key the link is the raw token and nothing else, exactly as before.
func TestWithNoKeyALinkThatLooksSignedIsNotAccepted(t *testing.T) {
	_, ts, _ := newServer(t)
	if res := getWith(t, ts, "/?access="+goldenToken, ""); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("a signed link on a legacy demo: %d", res.StatusCode)
	}
}

func TestLegacyCookieKeepsItsWeekLongLifeAndHasNoExpiryInIt(t *testing.T) {
	svc, ts, _ := newServer(t)
	res := getWith(t, ts, "/?access="+svc.cfg.AccessToken, "")
	c := sessionCookie(res)
	if c == nil || c.MaxAge != 7*24*3600 || strings.Contains(c.Value, ".") {
		t.Fatalf("legacy cookie: %+v", c)
	}
}

// Anyone who knows the access token can sign a cookie. A signed demo must not take one that lasts
// longer than a link could.
func TestAFarFutureCookieOpensNothing(t *testing.T) {
	_, ts, _ := signedServer(t)
	for _, exp := range []int64{goldenClock + 86701, goldenClock + 365*86400} {
		forged := signedCookieValue(goldenAccessToken, exp)
		for _, p := range []string{"/api/state", "/api/events", "/"} {
			if res := getWith(t, ts, p, forged); res.StatusCode != http.StatusUnauthorized {
				t.Errorf("a cookie for exp = now + %ds opened %s: %d", exp-goldenClock, p, res.StatusCode)
			}
		}
	}
	if res := getWith(t, ts, "/api/state", signedCookieValue(goldenAccessToken, goldenClock+86700)); res.StatusCode != 200 {
		t.Errorf("a cookie at the cap was refused: %d", res.StatusCode)
	}
}
