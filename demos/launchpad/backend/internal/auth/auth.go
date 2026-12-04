// Package auth is passwordless sign-in: a one-time code, then a session.
//
// The admin's code is texted to the number in a secret. A user's code is emailed to an address the admin
// approved. Both are the same code, kept the same way: a salted hash, 10 minutes, 5 guesses, 30 seconds
// between sends and 10 sends an hour. The admin's is the item OTP#owner, and an address has its own.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"launchpad/internal/access"
	"launchpad/internal/address"
	"launchpad/internal/apperr"
	"launchpad/internal/db"
	"launchpad/internal/limiter"
	"launchpad/internal/mail"
	"launchpad/internal/services"
	"launchpad/internal/sms"
	"launchpad/internal/users"
)

const (
	OTPMinutes      = 10
	MaxGuesses      = 5
	ResendSeconds   = 30
	MaxSendsPerHour = 10
	// MaxEmailsPerHour is how many sign-in codes are emailed in an hour, to every address together. A Gmail account
	// sends about 500 a day, and this stops one caller from using them all.
	MaxEmailsPerHour = 60
	codeDigits       = 6
	otpKey           = "OTP#owner" // there is one phone, so one code at a time
	otpSort          = "OTP"
	emailOTPPrefix   = "OTP#email:" // one code at a time for each address
	sessionSort      = "SESSION"
	notSentLogLine   = "Sign-in code not sent"
	notSentMetric    = "SignInNotSent"
	invalidCodeText  = "That code is wrong or has expired"
	sessionExpiredAt = "Your session has expired. Sign in again"
)

// otp is the stored state of the current code. Only a salted hash of the code is kept.
type otp struct {
	PK        string `dynamodbav:"pk"`
	SK        string `dynamodbav:"sk"`
	Salt      string `dynamodbav:"salt"`
	Hash      string `dynamodbav:"hash"`
	Attempts  int64  `dynamodbav:"attempts"`
	SentAt    int64  `dynamodbav:"sentAt"`
	HourStart int64  `dynamodbav:"hourStart"`
	HourCount int64  `dynamodbav:"hourCount"`
	TTL       int64  `dynamodbav:"ttl"`
}

type session struct {
	PK    string `dynamodbav:"pk"`
	SK    string `dynamodbav:"sk"`
	Email string `dynamodbav:"email"`
	TTL   int64  `dynamodbav:"ttl"`
}

func otpHash(salt, code string) (string, error) {
	key, err := hex.DecodeString(salt)
	if err != nil {
		return "", fmt.Errorf("the stored salt is not hex: %w", err)
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(code))
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// Start texts a one-time code to the owner's phone, if rawNumber is that phone.
//
// The caller learns nothing either way. A number that is not the owner's, a
// number that is, a send held back by a limit, a secret that is not set up and
// a failed send all end the same, so the answer cannot be used to find the
// number. The reason is logged and counted. Only a number that cannot be a
// phone number at all is refused, which says nothing about the right one.
func Start(ctx context.Context, svc *services.Services, rawNumber any) error {
	given, err := sms.NormaliseNumber(rawNumber)
	if err != nil {
		return err
	}
	if err := safeSendToOwner(ctx, svc, given); err != nil {
		reason := "error"
		if appErr, ok := apperr.As(err); ok {
			reason = appErr.Code
			svc.Log.Warn(notSentLogLine, "reason", reason)
		} else {
			// A failure of our own must look the same as everything else to the caller.
			svc.Log.Error(notSentLogLine, "reason", reason, "error", err)
		}
		svc.Metrics.Count(notSentMetric, "reason", reason)
	}
	return nil
}

// safeSendToOwner is sendToOwner with a panic turned into an error, so that a crash ends like
// every other reason for not sending and cannot be told apart from them.
func safeSendToOwner(ctx context.Context, svc *services.Services, given string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return sendToOwner(ctx, svc, given)
}

func sendToOwner(ctx context.Context, svc *services.Services, given string) error {
	owner, err := sms.SignInNumber(ctx, svc)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(owner), []byte(given)) != 1 {
		return apperr.New(403, "number_mismatch", "The number is not the owner's")
	}
	code, err := issueCode(ctx, svc, otpKey, nil)
	if err != nil {
		return err
	}
	if err := sms.SendCode(ctx, svc, owner, code, OTPMinutes); err != nil {
		return err
	}
	svc.Metrics.Count("SignInStarted")
	return nil
}

// tooSoon is the answer to a code asked for less than ResendSeconds after the last one.
func tooSoon() error {
	return apperr.New(429, "too_soon", fmt.Sprintf("Wait %d seconds before asking for another code", ResendSeconds))
}

// issueCode makes a new code for the item key and stores its salted hash, replacing the old one. It is a
// 429 too_soon if a code was made less than ResendSeconds ago and a 429 too_many after MaxSendsPerHour in
// the hour. Delivering the code is the caller's job.
//
// beforeWrite, if it is not nil, is called after those limits pass and before anything is stored, and its error
// stops the code. It is for a limit that is shared with other items.
//
// The write is conditional: the first code is written only if there is none, and a later one only if the item
// still has the sentAt that was read. Of several asks at the same moment one wins, and the others are a
// too_soon and send nothing.
func issueCode(ctx context.Context, svc *services.Services, key string, beforeWrite func() error) (string, error) {
	now := svc.Now()
	previous, err := db.GetAs[otp](ctx, svc.DB, key, otpSort)
	if err != nil {
		return "", err
	}
	hourStart, hourCount := now, int64(0)
	if previous != nil {
		if now-previous.SentAt < ResendSeconds {
			return "", tooSoon()
		}
		hourStart, hourCount = previous.HourStart, previous.HourCount
		if now-hourStart >= 3600 {
			hourStart, hourCount = now, 0
		}
	}
	if hourCount >= MaxSendsPerHour {
		return "", apperr.New(429, "too_many", "Too many codes requested. Try again later")
	}
	if beforeWrite != nil {
		if err := beforeWrite(); err != nil {
			return "", err
		}
	}

	code, err := newCode()
	if err != nil {
		return "", err
	}
	salt, err := randomHex(16)
	if err != nil {
		return "", err
	}
	hash, err := otpHash(salt, code)
	if err != nil {
		return "", err
	}
	cond := db.Cond(db.Absent("pk"))
	if previous != nil {
		cond = db.Equal("sentAt", previous.SentAt)
	}
	err = db.PutAs(ctx, svc.DB, otp{
		PK: key, SK: otpSort, Salt: salt, Hash: hash, Attempts: 0,
		SentAt: now, HourStart: hourStart, HourCount: hourCount + 1, TTL: now + OTPMinutes*60,
	}, cond)
	if errors.Is(err, db.ErrConditionFailed) {
		// Another ask got there first. It sends the code, and this one sends nothing.
		return "", tooSoon()
	}
	if err != nil {
		return "", err
	}
	return code, nil
}

// checkCode is whether code is the current code of the item key. It spends one of the 5 guesses before it looks
// at the code, so parallel guesses cannot beat the limit, and it deletes the code when it is right or the
// guesses are used. Every failure is a 400 invalid_code, so the answer says nothing about why.
//
// The delete that uses a correct code is conditional on the hash that was checked, so of several people who
// use one correct code at the same moment one deletes it and the rest are an invalid_code: a code signs in once.
func checkCode(ctx context.Context, svc *services.Services, key, code string) error {
	invalid := apperr.BadRequest("invalid_code", invalidCodeText)
	item, err := db.GetAs[otp](ctx, svc.DB, key, otpSort)
	if err != nil {
		return err
	}
	if item == nil || item.TTL <= svc.Now() {
		svc.Metrics.Count("SignInFailed")
		return invalid
	}
	seen := item.Hash
	// Count the guess before looking at it, so parallel guesses cannot beat the limit.
	item, err = db.UpdateAs[otp](ctx, svc.DB, key, otpSort,
		db.Update{Add: map[string]int64{"attempts": 1}},
		db.Less("attempts", MaxGuesses))
	if errors.Is(err, db.ErrConditionFailed) {
		// The guesses are used. Delete the code that was seen, and not a newer one that replaced it.
		if err := svc.DB.Delete(ctx, key, otpSort, db.Equal("hash", seen)); err != nil && !errors.Is(err, db.ErrConditionFailed) {
			return err
		}
		svc.Metrics.Count("SignInFailed")
		return invalid
	}
	if err != nil {
		return err
	}
	want, err := otpHash(item.Salt, code)
	if err != nil {
		return err
	}
	if !hmac.Equal([]byte(item.Hash), []byte(want)) {
		svc.Metrics.Count("SignInFailed")
		return invalid
	}
	err = svc.DB.Delete(ctx, key, otpSort, db.Equal("hash", item.Hash))
	if errors.Is(err, db.ErrConditionFailed) {
		// Somebody used this code, or asked for a new one, since it was read.
		svc.Metrics.Count("SignInFailed")
		return invalid
	}
	return err
}

// Result is a successful sign-in.
type Result struct {
	User  *users.User
	Token string
}

// Verify checks the code and returns the owner, signed in.
func Verify(ctx context.Context, svc *services.Services, rawCode any) (*Result, error) {
	code, ok := codeFrom(rawCode)
	if !ok {
		return nil, apperr.BadRequest("invalid_code", invalidCodeText)
	}
	if err := checkCode(ctx, svc, otpKey, code); err != nil {
		return nil, err
	}
	user, err := users.EnsureOwner(ctx, svc)
	if err != nil {
		return nil, err
	}
	svc.Metrics.Count("SignInSucceeded")
	token, err := newSession(ctx, svc, user.Email)
	if err != nil {
		return nil, err
	}
	return &Result{User: user, Token: token}, nil
}

// codeFrom is the six digits a person typed, or false if it is not that. It looks at the text only.
func codeFrom(raw any) (string, bool) {
	code, _ := raw.(string)
	code = strings.TrimSpace(code)
	return code, isSixDigits(code)
}

// --- a user's sign-in ----------------------------------------------------------

// The states the page is told after a user asks for access or for a code.
const (
	StateAdmin    = "admin"     // the address is the admin's, so use the phone
	StatePending  = "pending"   // the request waits for the admin
	StateDenied   = "denied"    // the admin refused it
	StateCodeSent = "code_sent" // the address is approved and a code is on its way by email
)

func emailOTPKey(addr string) string { return emailOTPPrefix + addr }

// StartEmail is the first step of a user's sign-in. It returns the state to show:
//
//   - the address is checked first. A 400 invalid_email or domain_not_allowed says so, and never lists the domains.
//   - the admin's address is answered "admin", and nothing is stored, sent or texted.
//   - an address with no request makes one, pending, and a pending request texts the admin if it has not been
//     texted and the budget allows. Whether the text goes never changes the answer.
//   - a denied address gets nothing.
//   - an approved address is emailed a code. Its failures are told as they are, since the address is
//     already known to be approved: 429 too_soon, 429 too_many and 502 mail_failed.
func StartEmail(ctx context.Context, svc *services.Services, rawEmail any) (string, error) {
	addr, err := address.Parse(rawEmail, svc.Settings.AllowedEmailDomains)
	if err != nil {
		return "", err
	}
	if addr == svc.Settings.SuperUserEmail {
		return StateAdmin, nil
	}
	req, created, err := access.Ensure(ctx, svc, addr)
	if err != nil {
		return "", err
	}
	if created {
		svc.Metrics.Count("ApprovalRequested")
	}
	switch req.Status {
	case access.Pending:
		access.NotifyAdmin(ctx, svc, req)
		return StatePending, nil
	case access.Approved:
		if err := sendEmailCode(ctx, svc, addr); err != nil {
			return "", err
		}
		return StateCodeSent, nil
	default:
		return StateDenied, nil
	}
}

func sendEmailCode(ctx context.Context, svc *services.Services, addr string) error {
	code, err := issueCode(ctx, svc, emailOTPKey(addr), func() error { return takeEmailSlot(ctx, svc) })
	if err != nil {
		return err
	}
	if err := svc.Mail.Send(ctx, mail.CodeMessage(addr, code, OTPMinutes)); err != nil {
		// The reason and the sender's own error, which the mail package has scrubbed of the login and the
		// recipient, go to the log. The person is told no more than that it failed.
		reason := mail.Reason(err)
		svc.Log.Error("Email code not sent", "reason", reason, "error", err)
		svc.Metrics.Count("EmailNotSent", "reason", reason)
		return apperr.New(502, "mail_failed", "We could not send the code")
	}
	svc.Metrics.Count("EmailCodeSent")
	return nil
}

// takeEmailSlot takes one use of the budget of sign-in emails, which all addresses share. It is called once an
// address has passed its own limits, and before the code is stored. Over the budget it is a 429 too_many, the same
// answer as the limit of one address, and it counts EmailSuppressed.
func takeEmailSlot(ctx context.Context, svc *services.Services) error {
	ok, err := limiter.Take(ctx, svc, "email", MaxEmailsPerHour)
	if err != nil {
		return err
	}
	if !ok {
		svc.Metrics.Count("EmailSuppressed")
		svc.Log.Warn("A sign-in email was held back: the budget for this hour is used")
		return apperr.New(429, "too_many", "Too many codes requested. Try again later")
	}
	return nil
}

// VerifyEmail checks the code emailed to an approved address and returns that user, signed in. Anything that
// is wrong, an address that is not approved and the admin's address included, is a 400 invalid_code, as a wrong
// code is.
func VerifyEmail(ctx context.Context, svc *services.Services, rawEmail, rawCode any) (*Result, error) {
	invalid := apperr.BadRequest("invalid_code", invalidCodeText)
	addr, err := address.Parse(rawEmail, svc.Settings.AllowedEmailDomains)
	if err != nil {
		return nil, invalid
	}
	code, ok := codeFrom(rawCode)
	if !ok || addr == svc.Settings.SuperUserEmail {
		return nil, invalid
	}
	req, err := access.Get(ctx, svc, addr)
	if err != nil {
		return nil, err
	}
	if req == nil || req.Status != access.Approved {
		return nil, invalid
	}
	if err := checkCode(ctx, svc, emailOTPKey(addr), code); err != nil {
		return nil, err
	}
	user, err := users.EnsureMember(ctx, svc, addr)
	if err != nil {
		return nil, err
	}
	svc.Metrics.Count("SignInSucceeded")
	token, err := newSession(ctx, svc, addr)
	if err != nil {
		return nil, err
	}
	user.Role = users.Member
	return &Result{User: user, Token: token}, nil
}

func sessionKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "SESSION#" + hex.EncodeToString(sum[:])
}

func newSession(ctx context.Context, svc *services.Services, email string) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("random session token: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	err := db.PutAs(ctx, svc.DB, session{
		PK: sessionKey(token), SK: sessionSort, Email: email,
		TTL: svc.Now() + int64(svc.Settings.SessionHours)*3600,
	}, nil)
	if err != nil {
		return "", err
	}
	return token, nil
}

// SessionUser is the signed-in person for a session token, with their role, or a 401.
//
// The role is worked out on every request from the session's address, not stored with the session:
//
//   - SuperUserEmail is the admin. Changing it ends the old owner's sessions, since their address is then
//     an ordinary one.
//   - Any other address is a user, and only while its ACCESS item is approved and its domain is one of the
//     allowed ones. A deny therefore works on that person's next request, and so does taking the domain out of
//     the list. An approval or the domain coming back makes their old sessions work again until they expire.
func SessionUser(ctx context.Context, svc *services.Services, token string) (*users.User, error) {
	if token == "" {
		return nil, apperr.Unauthorized()
	}
	item, err := db.GetAs[session](ctx, svc.DB, sessionKey(token), sessionSort)
	if err != nil {
		return nil, err
	}
	if item == nil || item.TTL <= svc.Now() {
		return nil, apperr.Unauthorized(sessionExpiredAt)
	}
	role := users.Member
	if item.Email == svc.Settings.SuperUserEmail {
		role = users.Admin
	} else {
		// The domain is checked on every request too, so taking a domain out of the list ends its members' sessions at once.
		if err := address.CheckDomain(item.Email, svc.Settings.AllowedEmailDomains); err != nil {
			return nil, apperr.Unauthorized(sessionExpiredAt)
		}
		req, err := access.Get(ctx, svc, item.Email)
		if err != nil {
			return nil, err
		}
		if req == nil || req.Status != access.Approved {
			return nil, apperr.Unauthorized(sessionExpiredAt)
		}
	}
	user, err := users.Get(ctx, svc, item.Email)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, apperr.Unauthorized(sessionExpiredAt)
	}
	user.Role = role
	return user, nil
}

// Logout ends a session. An unknown token is not an error.
func Logout(ctx context.Context, svc *services.Services, token string) error {
	if token == "" {
		return nil
	}
	return svc.DB.Delete(ctx, sessionKey(token), sessionSort, nil)
}

func isSixDigits(s string) bool {
	if len(s) != codeDigits {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func newCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", fmt.Errorf("random code: %w", err)
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

func randomHex(n int) (string, error) {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("random bytes: %w", err)
	}
	return hex.EncodeToString(raw), nil
}
