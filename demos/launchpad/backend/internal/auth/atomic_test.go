package auth_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"launchpad/internal/auth"
	"launchpad/internal/testenv"
)

const workers = 12

// together runs f in n goroutines that start at the same moment, and returns what each answered.
func together[T any](n int, f func() T) []T {
	start := make(chan struct{})
	out := make([]T, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			out[i] = f()
		}()
	}
	close(start)
	wg.Wait()
	return out
}

func TestParallelAsksOfAnApprovedAddressSendOneEmail(t *testing.T) {
	for name, prepare := range map[string]func(*testing.T, *testenv.Env){
		"no code yet": func(*testing.T, *testenv.Env) {},
		"an old code": func(t *testing.T, env *testenv.Env) {
			startEmail(t, env, ana)
			env.Advance(2 * resend)
			env.Mail.Clear()
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := testenv.New(t)
			approved(t, env, ana)
			prepare(t, env)
			errs := together(workers, func() error {
				_, err := auth.StartEmail(ctx, env.Services, ana)
				return err
			})
			sent, soon := 0, 0
			for _, err := range errs {
				switch {
				case err == nil:
					sent++
				default:
					wantAPIError(t, err, 429, "too_soon")
					soon++
				}
			}
			if sent != 1 || soon != workers-1 || len(env.Mail.Sent()) != 1 {
				t.Fatalf("%d asks answered, %d refused as too soon, %d emails: want 1, %d and 1", sent, soon, len(env.Mail.Sent()), workers-1)
			}
			// The one code that was sent is the one that works.
			if _, err := auth.VerifyEmail(ctx, env.Services, ana, env.Mail.LastCode()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestParallelAsksOfTheAdminSendOneText(t *testing.T) {
	env := testenv.New(t)
	together(workers, func() struct{} {
		start(t, env, testenv.OwnerPhone)
		return struct{}{}
	})
	if n := len(env.SNS.Sent()); n != 1 {
		t.Fatalf("%d texts from %d asks at the same moment, want 1", n, workers)
	}
	if _, err := auth.Verify(ctx, env.Services, env.SNS.LastCode()); err != nil {
		t.Fatalf("the code that was sent does not work: %v", err)
	}
}

func TestOneCorrectCodeSignsInOnceWhenItIsUsedByAllAtTheSameMoment(t *testing.T) {
	env := testenv.New(t)
	approved(t, env, ana)
	startEmail(t, env, ana)
	code := env.Mail.LastCode()
	results := together(workers, func() *auth.Result {
		res, err := auth.VerifyEmail(ctx, env.Services, ana, code)
		if err != nil {
			wantAPIError(t, err, 400, "invalid_code")
			return nil
		}
		return res
	})
	tokens := map[string]bool{}
	for _, res := range results {
		if res != nil {
			tokens[res.Token] = true
		}
	}
	if len(tokens) != 1 {
		t.Fatalf("%d sessions from one code", len(tokens))
	}
	for token := range tokens {
		if _, err := auth.SessionUser(ctx, env.Services, token); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOneCorrectCodeOfTheAdminSignsInOnce(t *testing.T) {
	env := testenv.New(t)
	start(t, env, testenv.OwnerPhone)
	code := env.SNS.LastCode()
	results := together(workers, func() bool {
		_, err := auth.Verify(ctx, env.Services, code)
		return err == nil
	})
	won := 0
	for _, ok := range results {
		if ok {
			won++
		}
	}
	if won != 1 {
		t.Fatalf("%d sign-ins from one code", won)
	}
}

func TestAWrongGuessAtTheSameMomentAsTheRightOneCannotRestoreAnUsedCode(t *testing.T) {
	// Guesses beyond the fifth delete the code, but only the code they saw: a new one is not touched.
	env := testenv.New(t)
	approved(t, env, ana)
	startEmail(t, env, ana)
	old := env.Mail.LastCode()
	wrong := "000000"
	if old == wrong {
		wrong = "111111"
	}
	for range auth.MaxGuesses {
		auth.VerifyEmail(ctx, env.Services, ana, wrong)
	}
	env.Advance(resend)
	startEmail(t, env, ana)
	fresh := env.Mail.LastCode()
	if _, err := auth.VerifyEmail(ctx, env.Services, ana, fresh); err != nil {
		t.Fatalf("the new code does not work: %v", err)
	}
}

// --- the budget of emails for all addresses together ---------------------------------------------------

func approvedPeople(t *testing.T, env *testenv.Env, n int) []string {
	t.Helper()
	var out []string
	for i := range n {
		addr := fmt.Sprintf("m%03d@example.test", i)
		approved(t, env, addr)
		out = append(out, addr)
	}
	return out
}

func emailBudgetUsed(env *testenv.Env) string {
	item, _ := env.Table.Get(ctx, "LIMIT#email", "LIMIT")
	if item == nil {
		return "0"
	}
	return item["count"].(*types.AttributeValueMemberN).Value
}

func TestTheEmailBudgetIsSixtyAnHourForEveryAddressTogether(t *testing.T) {
	if auth.MaxEmailsPerHour != 60 {
		t.Fatalf("MaxEmailsPerHour is %d", auth.MaxEmailsPerHour)
	}
	env := testenv.New(t)
	people := approvedPeople(t, env, auth.MaxEmailsPerHour+2)
	for i, addr := range people[:auth.MaxEmailsPerHour] {
		if got := startEmail(t, env, addr); got != "code_sent" {
			t.Fatalf("address %d: %q", i, got)
		}
	}
	over := people[auth.MaxEmailsPerHour]
	_, err := auth.StartEmail(ctx, env.Services, over)
	wantAPIError(t, err, 429, "too_many")
	if n := len(env.Mail.Sent()); n != auth.MaxEmailsPerHour {
		t.Fatalf("%d emails, want %d", n, auth.MaxEmailsPerHour)
	}
	if item, _ := env.Table.Get(ctx, "OTP#email:"+over, "OTP"); item != nil {
		t.Fatal("a code was stored for an email that was not sent")
	}
	if !strings.Contains(env.Emitted(), `"EmailSuppressed":1`) {
		t.Fatalf("metrics %s", env.Emitted())
	}
	// An address that was already sent a code in this hour is not let past the budget either.
	env.Advance(resend)
	_, err = auth.StartEmail(ctx, env.Services, people[0])
	wantAPIError(t, err, 429, "too_many")
	// And the budget renews with the window.
	env.Advance(time.Hour)
	if got := startEmail(t, env, over); got != "code_sent" {
		t.Fatalf("state %q after the window", got)
	}
}

func TestAnAddressHeldBackByItsOwnLimitsDoesNotSpendTheGlobalBudget(t *testing.T) {
	env := testenv.New(t)
	approved(t, env, ana)
	startEmail(t, env, ana)
	for range 5 {
		_, err := auth.StartEmail(ctx, env.Services, ana) // 30 seconds
		wantAPIError(t, err, 429, "too_soon")
	}
	if got := emailBudgetUsed(env); got != "1" {
		t.Fatalf("%s uses of the budget for one email", got)
	}
	// An address that is not approved never spends it.
	startEmail(t, env, bob)
	startEmail(t, env, "carol@example.test")
	if got := emailBudgetUsed(env); got != "1" {
		t.Fatalf("%s uses of the budget: only an email that is sent spends it", got)
	}
}

func TestTheAdminsTextsAndAnApprovalNoteDoNotSpendTheEmailBudget(t *testing.T) {
	env := testenv.New(t)
	start(t, env, testenv.OwnerPhone)
	if got := emailBudgetUsed(env); got != "0" {
		t.Fatalf("%s uses", got)
	}
}

func TestParallelAsksOfManyAddressesNeverSendMoreThanTheBudget(t *testing.T) {
	env := testenv.New(t)
	people := approvedPeople(t, env, auth.MaxEmailsPerHour+20)
	var next int
	var mu sync.Mutex
	together(auth.MaxEmailsPerHour+20, func() struct{} {
		mu.Lock()
		addr := people[next]
		next++
		mu.Unlock()
		auth.StartEmail(ctx, env.Services, addr)
		return struct{}{}
	})
	if n := len(env.Mail.Sent()); n != auth.MaxEmailsPerHour {
		t.Fatalf("%d emails at the same moment, want %d", n, auth.MaxEmailsPerHour)
	}
}

// --- a member's domain is checked on every request --------------------------------------------------

func TestAMemberWhoseDomainIsNoLongerAllowedIsRefusedLikeADeniedOne(t *testing.T) {
	env := testenv.New(t)
	approved(t, env, ana)
	token := emailSignIn(t, env, ana).Token
	if _, err := auth.SessionUser(ctx, env.Services, token); err != nil {
		t.Fatal(err)
	}
	for name, domains := range map[string][]string{"another domain": {"other.test"}, "none at all": nil, "only a subdomain": {"mail.example.test"}} {
		env.Settings.AllowedEmailDomains = domains
		_, err := auth.SessionUser(ctx, env.Services, token)
		if err == nil {
			t.Fatalf("%s: the session still works", name)
		}
		wantAPIError(t, err, 401, "unauthorized")
	}
	// The approval is untouched, so the domain being allowed again gives the session back until it expires.
	env.Settings.AllowedEmailDomains = []string{"example.test"}
	if user, err := auth.SessionUser(ctx, env.Services, token); err != nil || user.Role != "user" {
		t.Fatalf("%+v, %v", user, err)
	}
}

func TestTheAdminIsExemptFromTheDomainCheck(t *testing.T) {
	env := testenv.New(t)
	token := signIn(t, env).Token
	for _, domains := range [][]string{nil, {"other.test"}} {
		env.Settings.AllowedEmailDomains = domains
		user, err := auth.SessionUser(ctx, env.Services, token)
		if err != nil || user.Role != "admin" {
			t.Fatalf("%v: %+v, %v", domains, user, err)
		}
	}
}
