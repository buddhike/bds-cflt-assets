package mail_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/smithy-go"

	"launchpad/internal/mail"
)

var ctx = context.Background()

// secrets is a Secrets Manager that holds one value.
type secrets struct {
	mu    sync.Mutex
	value string
	err   error
	reads int
	hang  bool // never answers until the call's context ends
}

func (s *secrets) GetSecretValue(ctx context.Context, _ *secretsmanager.GetSecretValueInput, _ ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error) {
	s.mu.Lock()
	s.reads++
	hang := s.hang
	s.mu.Unlock()
	if hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	v := s.value
	return &secretsmanager.GetSecretValueOutput{SecretString: &v}, nil
}

const goodSecret = `{"username":"Sender@Example.test","password":"abcd efgh ijkl mnop"}`

// server is an in-process SMTP server. It records what it was sent, and whether it was sent before
// or after the TLS handshake.
type server struct {
	t        *testing.T
	ln       net.Listener
	cert     tls.Certificate
	pool     *x509.CertPool
	startTLS bool // whether it offers STARTTLS
	silent   bool // accepts connections and never says a word
	// stallAt is a command after which the server says nothing more: STARTTLS, AUTH, MAIL, RCPT or DATA, or DATA-END
	// for the end of the message.
	stallAt string

	mu       sync.Mutex
	clear    []string // commands before the handshake
	secure   []string // commands after it
	auth     string
	from, to string
	data     string
}

func newServer(t *testing.T, startTLS bool, silent ...bool) *server {
	t.Helper()
	return newServerWith(t, startTLS, len(silent) > 0 && silent[0], "")
}

// newStalledServer is a server that stops answering after the command stallAt.
func newStalledServer(t *testing.T, stallAt string) *server {
	t.Helper()
	return newServerWith(t, true, false, stallAt)
}

func newServerWith(t *testing.T, startTLS, silent bool, stallAt string) *server {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fake smtp"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA: true, BasicConstraintsValid: true, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &server{t: t, ln: ln, cert: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool: pool, startTLS: startTLS, silent: silent, stallAt: stallAt}
	t.Cleanup(func() { _ = ln.Close() })
	go s.serve()
	return s
}

func (s *server) port() int { return s.ln.Addr().(*net.TCPAddr).Port }

func (s *server) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(conn)
	}
}

func (s *server) record(secure bool, line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if secure {
		s.secure = append(s.secure, line)
	} else {
		s.clear = append(s.clear, line)
	}
}

func (s *server) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if s.silent {
		time.Sleep(5 * time.Second)
		return
	}
	secure := false
	write := func(c net.Conn, text string) { _, _ = c.Write([]byte(text)) }
	write(conn, "220 fake ESMTP\r\n")
	cur := conn
	r := textproto.NewReader(bufioReader(cur))
	for {
		line, err := r.ReadLine()
		if err != nil {
			return
		}
		s.record(secure, line)
		upper := strings.ToUpper(line)
		if s.stallAt != "" && strings.HasPrefix(upper, s.stallAt) {
			time.Sleep(5 * time.Second)
			return
		}
		switch {
		case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
			ext := "250-fake\r\n"
			if s.startTLS && !secure {
				ext += "250-STARTTLS\r\n"
			}
			ext += "250 AUTH PLAIN\r\n" // offered in the clear too, to show the client does not use it
			write(cur, ext)
		case upper == "STARTTLS":
			if !s.startTLS {
				write(cur, "502 not offered\r\n")
				continue
			}
			write(cur, "220 go ahead\r\n")
			tlsConn := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{s.cert}, MinVersion: tls.VersionTLS12})
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			cur, secure = tlsConn, true
			r = textproto.NewReader(bufioReader(cur))
		case strings.HasPrefix(upper, "AUTH PLAIN"):
			parts := strings.Fields(line)
			if len(parts) == 3 {
				raw, _ := base64.StdEncoding.DecodeString(parts[2])
				s.mu.Lock()
				s.auth = string(raw)
				s.mu.Unlock()
			}
			write(cur, "235 ok\r\n")
		case strings.HasPrefix(upper, "MAIL FROM:"):
			s.mu.Lock()
			s.from = strings.Trim(line[len("MAIL FROM:"):], "<> ")
			s.mu.Unlock()
			write(cur, "250 ok\r\n")
		case strings.HasPrefix(upper, "RCPT TO:"):
			s.mu.Lock()
			s.to = strings.Trim(line[len("RCPT TO:"):], "<> ")
			s.mu.Unlock()
			write(cur, "250 ok\r\n")
		case upper == "DATA":
			write(cur, "354 go\r\n")
			body, err := r.ReadDotLines()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.data = strings.Join(body, "\r\n")
			s.mu.Unlock()
			if s.stallAt == "DATA-END" {
				time.Sleep(5 * time.Second)
				return
			}
			write(cur, "250 queued\r\n")
		case upper == "QUIT":
			write(cur, "221 bye\r\n")
			return
		default:
			write(cur, "500 what\r\n")
		}
	}
}

func (s *server) login() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.auth
}

func (s *server) envelope() (from, to string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.from, s.to
}

func (s *server) message() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data
}

// before is the commands the server got before the TLS handshake.
func (s *server) before() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.clear...)
}

func (s *server) after() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.secure...)
}

func (s *server) saw(prefix string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range append(append([]string{}, s.clear...), s.secure...) {
		if strings.HasPrefix(strings.ToUpper(c), prefix) {
			return true
		}
	}
	return false
}

func (s *server) sender(secret string) (*mail.Sender, *secrets) {
	sec := &secrets{value: secret}
	return &mail.Sender{
		Secrets: sec, SecretID: "smtp", Host: "127.0.0.1", Port: s.port(), RootCAs: s.pool,
		Timeout: 5 * time.Second, Now: func() time.Time { return time.Date(2026, 12, 3, 1, 2, 3, 0, time.UTC) },
	}, sec
}

func wantReason(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || mail.Reason(err) != want {
		t.Fatalf("got %v (%s), want a %s failure", err, mail.Reason(err), want)
	}
}

func TestAMessageGoesOverSTARTTLSWithTheSecretsLoginAndAFixedSenderAndSubject(t *testing.T) {
	srv := newServer(t, true)
	sender, _ := srv.sender(goodSecret)
	if err := sender.Send(ctx, mail.CodeMessage("ana@example.test", "123456", 10)); err != nil {
		t.Fatal(err)
	}
	from, to := srv.envelope()
	if srv.login() != "\x00sender@example.test\x00abcdefghijklmnop" {
		t.Errorf("login %q: the spaces of the app password must be stripped and the username lower-cased", srv.login())
	}
	if from != "sender@example.test" || to != "ana@example.test" {
		t.Errorf("from %q to %q", from, to)
	}
	for _, c := range srv.before() {
		if strings.HasPrefix(strings.ToUpper(c), "AUTH") || strings.HasPrefix(strings.ToUpper(c), "MAIL") || strings.HasPrefix(strings.ToUpper(c), "DATA") {
			t.Errorf("%q was sent before TLS", c)
		}
	}
	for _, want := range []string{
		"From: sender@example.test", "To: ana@example.test", "Subject: " + mail.SubjectCode,
		"Date: Thu, 03 Dec 2026 01:02:03 +0000", "Content-Type: text/plain; charset=us-ascii",
		"Your Launchpad sign-in code is 123456. It works for 10 minutes.",
	} {
		if !strings.Contains(srv.message(), want) {
			t.Errorf("the message lacks %q:\n%s", want, srv.message())
		}
	}
	if strings.Count(srv.message(), "\nTo: ") != 1 || strings.Contains(strings.ToLower(srv.message()), "\nbcc:") || strings.Contains(strings.ToLower(srv.message()), "\ncc:") {
		t.Errorf("unexpected headers:\n%s", srv.message())
	}
}

func TestTheApprovalNoteHasItsOwnSubjectAndNoLink(t *testing.T) {
	srv := newServer(t, true)
	sender, _ := srv.sender(goodSecret)
	if err := sender.Send(ctx, mail.ApprovedMessage("ana@example.test")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(srv.message(), "Subject: "+mail.SubjectApproved) {
		t.Errorf("subject:\n%s", srv.message())
	}
	for _, link := range []string{"http://", "https://", "www."} {
		if strings.Contains(srv.message(), link) {
			t.Errorf("the note has a link (%s):\n%s", link, srv.message())
		}
	}
}

func TestAServerThatDoesNotOfferSTARTTLSIsRefusedAndNeverSeesThePassword(t *testing.T) {
	srv := newServer(t, false)
	sender, _ := srv.sender(goodSecret)
	err := sender.Send(ctx, mail.CodeMessage("ana@example.test", "123456", 10))
	wantReason(t, err, "send_failed")
	if !strings.Contains(err.Error(), "STARTTLS") {
		t.Errorf("the error does not say why: %v", err)
	}
	for _, cmd := range []string{"AUTH", "MAIL", "RCPT", "DATA", "STARTTLS"} {
		if srv.saw(cmd) {
			t.Errorf("the client sent %s to a server with no STARTTLS", cmd)
		}
	}
	if srv.login() != "" {
		t.Errorf("the password was sent: %q", srv.login())
	}
}

func TestACertificateThatDoesNotVerifyIsRefusedBeforeAnythingSecretIsSent(t *testing.T) {
	srv := newServer(t, true)
	sender, _ := srv.sender(goodSecret)
	sender.RootCAs = x509.NewCertPool() // trusts nobody
	wantReason(t, sender.Send(ctx, mail.CodeMessage("ana@example.test", "123456", 10)), "send_failed")
	if srv.login() != "" || srv.saw("MAIL") || srv.saw("DATA") {
		t.Errorf("the client carried on after a bad certificate: auth %q, %v %v", srv.login(), srv.before(), srv.after())
	}
}

func TestACertificateForAnotherNameIsRefused(t *testing.T) {
	srv := newServer(t, true)
	sender, _ := srv.sender(goodSecret)
	// The certificate is for 127.0.0.1. The sender is told to expect another host.
	sender.Host = "smtp.example.test"
	sender.Dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.ln.Addr().String())
	}
	wantReason(t, sender.Send(ctx, mail.CodeMessage("ana@example.test", "123456", 10)), "send_failed")
	if srv.login() != "" {
		t.Errorf("the password went to a server that is not the one named: %q", srv.login())
	}
}

func TestARecipientThatCouldInjectAHeaderOrAnotherRecipientIsRefusedBeforeAnyConnection(t *testing.T) {
	srv := newServer(t, true)
	sender, sec := srv.sender(goodSecret)
	for name, to := range map[string]string{
		"a line feed":       "ana@example.test\nBcc: evil@example.test",
		"a carriage return": "ana@example.test\r\nBcc: evil@example.test",
		"a second address":  "ana@example.test,evil@example.test",
		"a display name":    "Ana <ana@example.test>",
		"a space":           "ana @example.test",
		"upper case":        "Ana@example.test",
		"empty":             "",
		"non-ASCII":         "añana@example.test",
	} {
		err := sender.Send(ctx, mail.Message{To: to, Subject: mail.SubjectCode, Body: "x\n"})
		if mail.Reason(err) != "invalid_message" {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if sec.reads != 0 || len(srv.before()) != 0 {
		t.Errorf("a refused message touched the secret or the server: %d reads, %v", sec.reads, srv.before())
	}
}

func TestASubjectOrBodyThatCouldInjectAHeaderIsRefused(t *testing.T) {
	srv := newServer(t, true)
	sender, _ := srv.sender(goodSecret)
	for name, m := range map[string]mail.Message{
		"a subject with a line feed":       {To: "ana@example.test", Subject: "Hi\nBcc: evil@example.test", Body: "x\n"},
		"a subject with a carriage return": {To: "ana@example.test", Subject: "Hi\r\nBcc: evil@example.test", Body: "x\n"},
		"an empty subject":                 {To: "ana@example.test", Subject: "", Body: "x\n"},
		"a body with a nul":                {To: "ana@example.test", Subject: "Hi", Body: "x\x00y"},
		"a non-ASCII body":                 {To: "ana@example.test", Subject: "Hi", Body: "caf\u00e9\n"},
	} {
		if err := sender.Send(ctx, m); mail.Reason(err) != "invalid_message" {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if len(srv.before()) != 0 {
		t.Errorf("the server was contacted: %v", srv.before())
	}
}

func TestABodyLineThatIsADotCannotEndTheMessageEarly(t *testing.T) {
	srv := newServer(t, true)
	sender, _ := srv.sender(goodSecret)
	err := sender.Send(ctx, mail.Message{To: "ana@example.test", Subject: "Hi", Body: "one\n.\nRCPT TO:<evil@example.test>\n"})
	if err != nil {
		t.Fatal(err)
	}
	if _, to := srv.envelope(); to != "ana@example.test" || !strings.Contains(srv.message(), "RCPT TO:<evil@example.test>") {
		t.Errorf("to %q, data:\n%s", to, srv.message())
	}
}

func TestASecretThatIsNotSetUpIsANotConfiguredErrorAndNothingIsSent(t *testing.T) {
	srv := newServer(t, true)
	for name, value := range map[string]string{
		"the placeholder":               `{"username":"REPLACE_WITH_GMAIL_ADDRESS","password":"REPLACE_WITH_APP_PASSWORD"}`,
		"a placeholder password":        `{"username":"sender@example.test","password":"REPLACE_WITH_APP_PASSWORD"}`,
		"a placeholder username":        `{"username":"REPLACE_WITH_GMAIL_ADDRESS","password":"abcd efgh ijkl mnop"}`,
		"not JSON":                      "sender@example.test:abcd",
		"empty":                         "",
		"a JSON array":                  `["a","b"]`,
		"no password":                   `{"username":"sender@example.test"}`,
		"an empty password":             `{"username":"sender@example.test","password":"  "}`,
		"no username":                   `{"password":"abcdefghijklmnop"}`,
		"a username that is no address": `{"username":"sender","password":"abcdefghijklmnop"}`,
		"a username with a line break":  "{\"username\":\"sender@example.test\\r\\nBcc: x@example.test\",\"password\":\"abcdefghijklmnop\"}",
		"a non-ASCII password":          `{"username":"sender@example.test","password":"pässwörd"}`,
		"a too long password":           `{"username":"sender@example.test","password":"` + strings.Repeat("a", 200) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			sender, _ := srv.sender(value)
			err := sender.Send(ctx, mail.CodeMessage("ana@example.test", "123456", 10))
			wantReason(t, err, "not_configured")
			if !errors.Is(err, mail.ErrNotConfigured) {
				t.Errorf("errors.Is does not see ErrNotConfigured in %v", err)
			}
			for _, secret := range []string{"abcdefghijklmnop", "abcd efgh"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("the error holds the password: %v", err)
				}
			}
		})
	}
	if len(srv.before()) != 0 {
		t.Errorf("the server was contacted: %v", srv.before())
	}
}

func TestAnUnreadableSecretIsNotConfiguredToo(t *testing.T) {
	srv := newServer(t, true)
	sender, sec := srv.sender(goodSecret)
	sec.err = errors.New("AccessDeniedException: arn:aws:secretsmanager:us-east-1:123456789012:secret:x")
	err := sender.Send(ctx, mail.CodeMessage("ana@example.test", "123456", 10))
	wantReason(t, err, "not_configured")
	if strings.Contains(err.Error(), "123456789012") {
		t.Errorf("the account is in the error: %v", err)
	}
	sender.SecretID = ""
	wantReason(t, sender.Send(ctx, mail.CodeMessage("ana@example.test", "123456", 10)), "not_configured")
}

func TestTheSecretIsReadOnEverySend(t *testing.T) {
	srv := newServer(t, true)
	sender, sec := srv.sender(goodSecret)
	if err := sender.Send(ctx, mail.CodeMessage("ana@example.test", "123456", 10)); err != nil {
		t.Fatal(err)
	}
	sec.mu.Lock()
	sec.value = `{"username":"second@example.test","password":"zzzz yyyy xxxx wwww"}`
	sec.mu.Unlock()
	if err := sender.Send(ctx, mail.CodeMessage("ana@example.test", "654321", 10)); err != nil {
		t.Fatal(err)
	}
	if from, _ := srv.envelope(); sec.reads != 2 || from != "second@example.test" || srv.login() != "\x00second@example.test\x00zzzzyyyyxxxxwwww" {
		t.Errorf("%d reads, from %q, auth %q", sec.reads, from, srv.login())
	}
}

func TestAServerThatDoesNotAnswerIsGivenUpOnAtTheTimeout(t *testing.T) {
	srv := newServer(t, true, true)
	sender, _ := srv.sender(goodSecret)
	sender.Timeout = 300 * time.Millisecond
	began := time.Now()
	err := sender.Send(ctx, mail.CodeMessage("ana@example.test", "123456", 10))
	wantReason(t, err, "send_failed")
	if took := time.Since(began); took > 3*time.Second {
		t.Fatalf("took %s to give up on a 300ms timeout", took)
	}
}

func TestTheDefaultTimeoutIsFifteenSeconds(t *testing.T) {
	if mail.DefaultTimeout != 15*time.Second {
		t.Fatalf("default timeout %s", mail.DefaultTimeout)
	}
}

func TestACanceledContextStopsASend(t *testing.T) {
	srv := newServer(t, true, true)
	sender, _ := srv.sender(goodSecret)
	c, cancel := context.WithCancel(ctx)
	time.AfterFunc(100*time.Millisecond, cancel)
	began := time.Now()
	wantReason(t, sender.Send(c, mail.CodeMessage("ana@example.test", "123456", 10)), "send_failed")
	if time.Since(began) > 3*time.Second {
		t.Fatal("a canceled send kept waiting")
	}
}

func TestAnErrorFromTheServerDoesNotQuoteTheAccountOrThePassword(t *testing.T) {
	// A connection that is refused at the dial reports the address it tried, which is fine, but a
	// server's own text must be scrubbed of the login.
	srv := newServer(t, true)
	sender, _ := srv.sender(`{"username":"sender@example.test","password":"abcdefghijklmnop"}`)
	sender.Dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return nil, errors.New("dial for sender@example.test with abcdefghijklmnop to ana@example.test failed")
	}
	err := sender.Send(ctx, mail.CodeMessage("ana@example.test", "123456", 10))
	wantReason(t, err, "send_failed")
	for _, leak := range []string{"sender@example.test", "abcdefghijklmnop", "ana@example.test"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("the error holds %q: %v", leak, err)
		}
	}
}

func TestReasonOfAnErrorThatIsNotOurs(t *testing.T) {
	if got := mail.Reason(errors.New("boom")); got != "error" {
		t.Fatalf("got %q", got)
	}
}

func TestAServerThatStopsAnsweringAtAnyStageIsGivenUpOnAtTheTimeout(t *testing.T) {
	for _, stage := range []string{"STARTTLS", "AUTH", "MAIL", "RCPT", "DATA", "DATA-END"} {
		t.Run(stage, func(t *testing.T) {
			srv := newStalledServer(t, stage)
			sender, _ := srv.sender(goodSecret)
			sender.Timeout = 300 * time.Millisecond
			began := time.Now()
			err := sender.Send(ctx, mail.CodeMessage("ana@example.test", "123456", 10))
			wantReason(t, err, "send_failed")
			if took := time.Since(began); took > 3*time.Second {
				t.Fatalf("took %s to give up on a 300ms timeout", took)
			}
		})
	}
}

func TestAServerThatStopsAnsweringAfterTheMessageWasAcceptedIsNotAFailure(t *testing.T) {
	srv := newStalledServer(t, "QUIT")
	sender, _ := srv.sender(goodSecret)
	sender.Timeout = 300 * time.Millisecond
	began := time.Now()
	if err := sender.Send(ctx, mail.CodeMessage("ana@example.test", "123456", 10)); err != nil {
		t.Fatalf("the message was accepted, and a QUIT that goes wrong does not unsend it: %v", err)
	}
	if time.Since(began) > 3*time.Second {
		t.Fatal("it waited for the server's goodbye for too long")
	}
}

func TestReadingTheSecretIsInsideTheOverallDeadline(t *testing.T) {
	srv := newServer(t, true)
	sender, sec := srv.sender(goodSecret)
	sec.hang = true
	sender.Timeout = 300 * time.Millisecond
	began := time.Now()
	err := sender.Send(ctx, mail.CodeMessage("ana@example.test", "123456", 10))
	wantReason(t, err, "not_configured")
	if took := time.Since(began); took > 3*time.Second {
		t.Fatalf("took %s: the read of the secret is not under the 300ms timeout", took)
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Errorf("the error does not say that it ran out of time: %v", err)
	}
	if len(srv.before()) != 0 {
		t.Fatal("the server was contacted without a login")
	}
}

func TestTheAWSErrorCodeIsKeptAndItsMessageIsNot(t *testing.T) {
	srv := newServer(t, true)
	sender, sec := srv.sender(goodSecret)
	sec.err = &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "User arn:aws:sts::123456789012:assumed-role/x is not authorized on arn:aws:secretsmanager:us-east-1:123456789012:secret:smtp"}
	err := sender.Send(ctx, mail.CodeMessage("ana@example.test", "123456", 10))
	wantReason(t, err, "not_configured")
	if !strings.Contains(err.Error(), "AccessDeniedException") {
		t.Errorf("the code is not in the error: %v", err)
	}
	for _, leak := range []string{"123456789012", "assumed-role", "arn:aws"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("the error holds %q: %v", leak, err)
		}
	}
	// A wrapped one is found too, and an error that is not AWS's is "unknown".
	sec.err = fmt.Errorf("operation error Secrets Manager: GetSecretValue: %w", &smithy.GenericAPIError{Code: "ResourceNotFoundException", Message: "secret 123456789012"})
	if err := sender.Send(ctx, mail.CodeMessage("ana@example.test", "123456", 10)); !strings.Contains(err.Error(), "ResourceNotFoundException") || strings.Contains(err.Error(), "123456789012") {
		t.Errorf("%v", err)
	}
	sec.err = errors.New("something else, with the account 123456789012")
	if err := sender.Send(ctx, mail.CodeMessage("ana@example.test", "123456", 10)); !strings.Contains(err.Error(), "unknown") || strings.Contains(err.Error(), "123456789012") {
		t.Errorf("%v", err)
	}
}
