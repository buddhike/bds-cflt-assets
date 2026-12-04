// Package mail sends the two short emails of the email sign-in over Gmail's SMTP service, with the
// standard library's client and no new dependency.
//
// The sender is a Gmail account whose address and app password are in a Secrets Manager secret. The
// secret is read on every send, so replacing it needs no deploy. A message always has the same From,
// which is that address, and a fixed subject for its kind. The only text a person supplies is the
// recipient's address, and Send refuses anything but a plain one, so a header cannot be injected.
//
// STARTTLS is required and the server's certificate is checked: a server that does not offer
// STARTTLS is not sent the password, and one whose certificate does not verify is not sent anything
// after the handshake. A send gives up after Timeout, 15 seconds unless set.
package mail

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/smithy-go"

	"launchpad/internal/address"
)

// Subjects are fixed. A message never takes its subject from a request.
const (
	SubjectCode     = "Your Launchpad sign-in code"
	SubjectApproved = "Your Launchpad access was approved"
)

// DefaultTimeout is how long a send may take altogether: connecting, STARTTLS, signing in and sending.
const DefaultTimeout = 15 * time.Second

const maxPassword = 128

// Reasons, for the EmailNotSent metric and the log. They name what went wrong and nothing else.
const (
	ReasonNotConfigured   = "not_configured"
	ReasonInvalidMessage  = "invalid_message"
	ReasonSendFailed      = "send_failed"
	reasonUnclassifiedErr = "error"
)

var (
	// ErrNotConfigured is the sender secret being a placeholder, missing, unreadable or malformed.
	ErrNotConfigured = errors.New("the mail sender is not set up")
	// ErrInvalidMessage is a message that could not be sent safely, such as a recipient with a line break in it.
	ErrInvalidMessage = errors.New("the message is not valid")
	// ErrSendFailed is a failure to deliver to the server, including a server that does not offer
	// STARTTLS, a certificate that does not verify, and a timeout.
	ErrSendFailed = errors.New("the message could not be sent")
)

// Reason is a short, stable word for why a send failed, or "error" for an error that is none of ours.
func Reason(err error) string {
	switch {
	case errors.Is(err, ErrNotConfigured):
		return ReasonNotConfigured
	case errors.Is(err, ErrInvalidMessage):
		return ReasonInvalidMessage
	case errors.Is(err, ErrSendFailed):
		return ReasonSendFailed
	}
	return reasonUnclassifiedErr
}

// Message is one plain text email to one address.
type Message struct {
	To      string
	Subject string
	Body    string
}

// CodeMessage is the email that carries a sign-in code. It holds the code and how long it lasts.
func CodeMessage(to, code string, minutes int) Message {
	return Message{
		To:      to,
		Subject: SubjectCode,
		Body: fmt.Sprintf("Your Launchpad sign-in code is %s. It works for %d minutes.\n\n"+
			"If you did not ask for it, ignore this message.\n", code, minutes),
	}
}

// ApprovedMessage is the note that says a person may sign in. It has no link: the function that sends it
// does not know the site's address.
func ApprovedMessage(to string) Message {
	return Message{
		To:      to,
		Subject: SubjectApproved,
		Body: "The admin approved your access to Launchpad.\n\n" +
			"Open Launchpad and enter this email address to get a sign-in code.\n",
	}
}

// SecretReader is the part of the Secrets Manager client the sender uses.
type SecretReader interface {
	GetSecretValue(ctx context.Context, in *secretsmanager.GetSecretValueInput, opts ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error)
}

// Sender sends messages through one SMTP server.
type Sender struct {
	Secrets  SecretReader
	SecretID string
	Host     string
	Port     int

	// Timeout is the longest a send may take. Zero means DefaultTimeout.
	Timeout time.Duration
	// RootCAs verifies the server's certificate. Nil means the system's roots. Tests set it.
	RootCAs *x509.CertPool
	// Dial opens the connection. Nil means a plain TCP dial. Tests set it.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
	// Now is the time for the Date header. Nil means time.Now.
	Now func() time.Time
}

type credentials struct {
	user, password string
}

type secretValue struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// credentials reads the sender from the secret. A placeholder, a missing or unreadable secret and a value that
// is not what a Gmail login looks like are all ErrNotConfigured. The value is never in the error.
func (s *Sender) credentials(ctx context.Context) (credentials, error) {
	if s.SecretID == "" || s.Secrets == nil {
		return credentials{}, fmt.Errorf("%w: no secret is named", ErrNotConfigured)
	}
	out, err := s.Secrets.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: &s.SecretID})
	if err != nil {
		// The code says why, such as AccessDeniedException or ResourceNotFoundException, and is the only part
		// of AWS's answer that is kept: its message can hold the account and the ARN.
		return credentials{}, fmt.Errorf("%w: the secret cannot be read (%s)", ErrNotConfigured, awsErrorCode(err))
	}
	if out == nil || out.SecretString == nil {
		return credentials{}, fmt.Errorf("%w: the secret has no text value", ErrNotConfigured)
	}
	var v secretValue
	if err := json.Unmarshal([]byte(*out.SecretString), &v); err != nil {
		return credentials{}, fmt.Errorf("%w: the secret is not JSON with a username and a password", ErrNotConfigured)
	}
	if strings.Contains(strings.ToUpper(v.Username+v.Password), "REPLACE_WITH") {
		return credentials{}, fmt.Errorf("%w: the secret is still the placeholder", ErrNotConfigured)
	}
	user, err := address.Normalise(v.Username)
	if err != nil {
		return credentials{}, fmt.Errorf("%w: the username is not an email address", ErrNotConfigured)
	}
	// Google shows an app password in groups, with spaces. They are not part of it.
	password := strings.Join(strings.Fields(v.Password), "")
	if password == "" || len(password) > maxPassword || !printable(password) {
		return credentials{}, fmt.Errorf("%w: the password is empty or not plain text", ErrNotConfigured)
	}
	return credentials{user: user, password: password}, nil
}

// awsErrorCode is the code of an AWS error, "timeout" for a call that ran out of time, and "unknown" for anything else.
func awsErrorCode(err error) string {
	var api smithy.APIError
	switch {
	case errors.As(err, &api) && api.ErrorCode() != "":
		return api.ErrorCode()
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	return "unknown"
}

// printable is whether s has only the characters 0x21 to 0x7e.
func printable(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// validate refuses a message that could put a second header or a second recipient in the mail.
func (m Message) validate() error {
	if !address.Plain(m.To) {
		return fmt.Errorf("%w: the recipient is not a plain email address", ErrInvalidMessage)
	}
	for i := 0; i < len(m.Subject); i++ {
		if m.Subject[i] < 0x20 || m.Subject[i] > 0x7e {
			return fmt.Errorf("%w: the subject has a control or non-ASCII character", ErrInvalidMessage)
		}
	}
	if m.Subject == "" {
		return fmt.Errorf("%w: no subject", ErrInvalidMessage)
	}
	for i := 0; i < len(m.Body); i++ {
		if c := m.Body[i]; c >= 0x80 || (c < 0x20 && c != '\n' && c != '\r' && c != '\t') || c == 0x7f {
			return fmt.Errorf("%w: the body has a control or non-ASCII character", ErrInvalidMessage)
		}
	}
	return nil
}

// Send delivers the message from the Gmail account in the secret.
func (s *Sender) Send(ctx context.Context, msg Message) error {
	if err := msg.validate(); err != nil {
		return err
	}
	// The deadline covers reading the secret as well, so a send takes at most Timeout altogether.
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	creds, err := s.credentials(ctx)
	if err != nil {
		return err
	}
	if err := s.deliver(ctx, creds, msg); err != nil {
		// What a server says can quote the account or the recipient back. Keep it out of the error.
		text := strings.NewReplacer(creds.password, "[password]", creds.user, "[sender]", msg.To, "[recipient]").Replace(err.Error())
		return fmt.Errorf("%w: %s", ErrSendFailed, text)
	}
	return nil
}

func (s *Sender) deliver(ctx context.Context, creds credentials, msg Message) error {
	dial := s.Dial
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	conn, err := dial(ctx, "tcp", net.JoinHostPort(s.Host, strconv.Itoa(s.Port)))
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	// The deadline covers every read and write, the TLS handshake included. Closing on cancel covers
	// a context that ends for another reason.
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	client, err := smtp.NewClient(conn, s.Host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("greeting: %w", err)
	}
	defer client.Close()

	// STARTTLS is required before anything secret is sent. Go's PlainAuth would send the password
	// in clear to a server on localhost, so the check is made here and not left to it.
	if ok, _ := client.Extension("STARTTLS"); !ok {
		return errors.New("the server does not offer STARTTLS, so the password is not sent")
	}
	if err := client.StartTLS(&tls.Config{ServerName: s.Host, RootCAs: s.RootCAs, MinVersion: tls.VersionTLS12}); err != nil {
		return fmt.Errorf("STARTTLS: %w", err)
	}
	if err := client.Auth(smtp.PlainAuth("", creds.user, creds.password, s.Host)); err != nil {
		return fmt.Errorf("sign in: %w", err)
	}
	if err := client.Mail(creds.user); err != nil {
		return fmt.Errorf("MAIL FROM: %w", err)
	}
	if err := client.Rcpt(msg.To); err != nil {
		return fmt.Errorf("RCPT TO: %w", err)
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("DATA: %w", err)
	}
	text, err := s.format(creds.user, msg)
	if err != nil {
		_ = w.Close()
		return err
	}
	if _, err := w.Write(text); err != nil {
		return fmt.Errorf("write the message: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("finish the message: %w", err)
	}
	// The server has accepted the message. A QUIT that goes wrong does not unsend it.
	_ = client.Quit()
	return nil
}

// format is the message as it goes on the wire, apart from dot stuffing and line ends, which the
// client's data writer does.
func (s *Sender) format(from string, msg Message) ([]byte, error) {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	id := make([]byte, 12)
	if _, err := rand.Read(id); err != nil {
		return nil, fmt.Errorf("random message id: %w", err)
	}
	var b strings.Builder
	header := func(name, value string) { b.WriteString(name + ": " + value + "\r\n") }
	header("From", from)
	header("To", msg.To)
	header("Subject", msg.Subject)
	header("Date", now().UTC().Format(time.RFC1123Z))
	header("Message-ID", "<"+hex.EncodeToString(id)+"@"+address.Domain(from)+">")
	header("MIME-Version", "1.0")
	header("Content-Type", "text/plain; charset=us-ascii")
	header("Content-Transfer-Encoding", "7bit")
	header("Auto-Submitted", "auto-generated")
	b.WriteString("\r\n")
	b.WriteString(strings.ReplaceAll(strings.ReplaceAll(msg.Body, "\r\n", "\n"), "\n", "\r\n"))
	return []byte(b.String()), nil
}
