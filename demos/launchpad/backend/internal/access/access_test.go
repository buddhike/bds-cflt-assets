package access_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"launchpad/internal/access"
	"launchpad/internal/apperr"
	"launchpad/internal/services"
	"launchpad/internal/testenv"
)

var ctx = context.Background()

const (
	ana = "ana@example.test"
	bob = "bob@example.test"
)

func ensure(t *testing.T, env *testenv.Env, email string) *access.Request {
	t.Helper()
	req, _, err := access.Ensure(ctx, env.Services, email)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestARequestIsCreatedPendingAndNotNotified(t *testing.T) {
	env := testenv.New(t)
	req, created, err := access.Ensure(ctx, env.Services, ana)
	if err != nil || !created {
		t.Fatalf("%+v, created %v, %v", req, created, err)
	}
	if req.Status != access.Pending || req.Notified || req.RequestedAt != env.Now() || req.DecidedAt != 0 || req.Email() != ana {
		t.Fatalf("%+v", req)
	}
	stored, _ := env.Table.Get(ctx, "ACCESS", ana)
	if _, there := stored["decidedAt"]; there {
		t.Errorf("decidedAt is stored while the request is pending: %v", stored)
	}
	if req.TTL != env.Now()+30*24*3600 || stored["ttl"] == nil {
		t.Errorf("a pending request expires 30 days after it was made: ttl %d, stored %v", req.TTL, stored)
	}
}

func TestAskingAgainFindsTheRequestAndDoesNotRewriteIt(t *testing.T) {
	env := testenv.New(t)
	first := ensure(t, env, ana)
	env.Advance(time.Hour)
	again, created, err := access.Ensure(ctx, env.Services, ana)
	if err != nil || created || again.RequestedAt != first.RequestedAt {
		t.Fatalf("%+v, created %v, %v", again, created, err)
	}
}

func TestTwoRequestsAtTheSameMomentMakeOneRequest(t *testing.T) {
	env := testenv.New(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	made := 0
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, created, err := access.Ensure(ctx, env.Services, ana)
			if err != nil {
				t.Error(err)
			}
			if created {
				mu.Lock()
				made++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if made != 1 {
		t.Fatalf("%d requests were created", made)
	}
}

func TestTheListIsNewestFirstAndAPendingRequestHasNoDecisionTime(t *testing.T) {
	env := testenv.New(t)
	ensure(t, env, ana)
	env.Advance(10 * time.Second)
	ensure(t, env, bob)
	env.Advance(10 * time.Second)
	if _, err := access.Approve(ctx, env.Services, ana); err != nil {
		t.Fatal(err)
	}
	list, _, err := access.List(ctx, env.Services)
	if err != nil || len(list) != 2 {
		t.Fatalf("%v, %v", list, err)
	}
	if list[0].Email() != bob || list[1].Email() != ana {
		t.Fatalf("order %s, %s", list[0].Email(), list[1].Email())
	}
	if e := list[0].Entry(); e.Status != "pending" || e.DecidedAt != nil || e.RequestedAt != env.Now()-10 {
		t.Fatalf("pending entry %+v", e)
	}
	if e := list[1].Entry(); e.Status != "approved" || e.DecidedAt == nil || *e.DecidedAt != env.Now() {
		t.Fatalf("approved entry %+v", e)
	}
}

func TestTheListOfNothingIsEmpty(t *testing.T) {
	env := testenv.New(t)
	list, _, err := access.List(ctx, env.Services)
	if err != nil || len(list) != 0 {
		t.Fatalf("%v, %v", list, err)
	}
}

func TestDecisionsMoveBetweenStatesAsTheDesignSays(t *testing.T) {
	type step struct {
		approve bool
		want    string
		changed bool
	}
	cases := []struct {
		name  string
		start string // status to put the request in first, through the allowed calls
		steps []step
	}{
		{"approve a pending request", "", []step{{true, "approved", true}}},
		{"deny a pending request", "", []step{{false, "denied", true}}},
		{"approve twice", "", []step{{true, "approved", true}, {true, "approved", false}}},
		{"deny twice", "", []step{{false, "denied", true}, {false, "denied", false}}},
		{"deny after approving revokes", "", []step{{true, "approved", true}, {false, "denied", true}}},
		{"approve after denying restores", "", []step{{false, "denied", true}, {true, "approved", true}}},
		{"flip and flip back", "", []step{{true, "approved", true}, {false, "denied", true}, {true, "approved", true}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := testenv.New(t)
			ensure(t, env, ana)
			for i, s := range c.steps {
				env.Advance(time.Minute)
				decide := access.Deny
				if s.approve {
					decide = access.Approve
				}
				d, err := decide(ctx, env.Services, ana)
				if err != nil || d.Changed != s.changed || d.Request.Status != s.want {
					t.Fatalf("step %d: %+v, %v", i, d, err)
				}
				stored, _ := access.Get(ctx, env.Services, ana)
				if stored.Status != s.want {
					t.Fatalf("step %d stored %s", i, stored.Status)
				}
				if s.changed && stored.DecidedAt != env.Now() {
					t.Fatalf("step %d: decidedAt %d, want %d", i, stored.DecidedAt, env.Now())
				}
			}
		})
	}
}

func TestARepeatedDecisionDoesNotMoveTheDecisionTime(t *testing.T) {
	env := testenv.New(t)
	ensure(t, env, ana)
	first, _ := access.Approve(ctx, env.Services, ana)
	env.Advance(time.Hour)
	second, err := access.Approve(ctx, env.Services, ana)
	if err != nil || second.Changed || second.Request.DecidedAt != first.Request.DecidedAt {
		t.Fatalf("%+v, %v", second, err)
	}
}

func TestADecisionOnAnAddressThatNeverAskedIsA404AndCreatesNothing(t *testing.T) {
	env := testenv.New(t)
	_, err := access.Approve(ctx, env.Services, ana)
	if e, ok := apperr.As(err); !ok || e.Status != 404 {
		t.Fatalf("approve: %v", err)
	}
	_, err = access.Deny(ctx, env.Services, ana)
	if e, ok := apperr.As(err); !ok || e.Status != 404 {
		t.Fatalf("deny: %v", err)
	}
	if item, _ := env.Table.Get(ctx, "ACCESS", ana); item != nil {
		t.Fatalf("a decision created an item: %v", item)
	}
}

// --- the budget of texts -----------------------------------------------------

func slots(t *testing.T, env *testenv.Env, n int) int {
	t.Helper()
	taken := 0
	for range n {
		ok, err := access.TakeSlot(ctx, env.Services)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			taken++
		}
	}
	return taken
}

func TestThreeSlotsAWindowAndNoMore(t *testing.T) {
	env := testenv.New(t)
	if got := slots(t, env, 10); got != 3 {
		t.Fatalf("%d slots in a window, want 3", got)
	}
}

func TestTheWindowOpensAtTheFirstTextAndDoesNotSlide(t *testing.T) {
	env := testenv.New(t)
	slots(t, env, 1) // opens the window at t0
	env.Advance(30 * time.Minute)
	slots(t, env, 1)
	env.Advance(29*time.Minute + 59*time.Second) // t0 + 3599 s
	if got := slots(t, env, 5); got != 1 {
		t.Fatalf("%d slots at the last second of the window, want the 1 that is left", got)
	}
	env.Advance(time.Second) // t0 + 3600 s: a new window
	if got := slots(t, env, 5); got != 3 {
		t.Fatalf("%d slots in the next window, want 3", got)
	}
	// The new window opened at the text that followed the old one, not at the clock's hour.
	env.Advance(59*time.Minute + 59*time.Second)
	if got := slots(t, env, 1); got != 0 {
		t.Fatalf("a slot was given before the new window was over")
	}
	env.Advance(time.Second)
	if got := slots(t, env, 5); got != 3 {
		t.Fatalf("%d slots after the second window, want 3", got)
	}
}

func TestParallelRequestsCannotTakeMoreSlotsThanThereAre(t *testing.T) {
	env := testenv.New(t)
	const workers = 20
	results := make(chan bool, workers)
	for range workers {
		go func() {
			ok, err := access.TakeSlot(ctx, env.Services)
			if err != nil {
				t.Error(err)
			}
			results <- ok
		}()
	}
	taken := 0
	for range workers {
		if <-results {
			taken++
		}
	}
	if taken != 3 {
		t.Fatalf("%d slots taken at the same moment, want 3", taken)
	}
}

func TestParallelRequestsAtTheStartOfANewWindowOpenOneWindow(t *testing.T) {
	env := testenv.New(t)
	slots(t, env, 3)
	env.Advance(time.Hour)
	const workers = 20
	results := make(chan bool, workers)
	for range workers {
		go func() {
			ok, _ := access.TakeSlot(ctx, env.Services)
			results <- ok
		}()
	}
	taken := 0
	for range workers {
		if <-results {
			taken++
		}
	}
	if taken != 3 {
		t.Fatalf("%d slots taken at the start of a window, want 3", taken)
	}
}

// --- the text itself -----------------------------------------------------------

func TestANewRequestTextsTheAdminAtTheNumberInTheSecretAndNamesTheAddress(t *testing.T) {
	env := testenv.New(t)
	req := ensure(t, env, ana)
	access.NotifyAdmin(ctx, env.Services, req)

	sent := env.SNS.Sent()
	if len(sent) != 1 || sent[0].Number != testenv.OwnerPhone {
		t.Fatalf("sent %+v", sent)
	}
	msg := sent[0].Message
	if !strings.Contains(msg, ana) {
		t.Errorf("the text does not name the requester: %q", msg)
	}
	for _, link := range []string{"http", "://", "www."} {
		if strings.Contains(msg, link) {
			t.Errorf("the text has a link (%s): %q", link, msg)
		}
	}
	if stored, _ := access.Get(ctx, env.Services, ana); !stored.Notified {
		t.Error("the request is not marked notified")
	}
	if got := env.Emitted(); !strings.Contains(got, `"ApprovalSmsSent":1`) {
		t.Errorf("metrics %s", got)
	}
	if in := sent[0].Input; in.TopicArn != nil || in.TargetArn != nil || *in.MessageAttributes["AWS.SNS.SMS.SMSType"].StringValue != "Transactional" {
		t.Errorf("destination %+v", in)
	}
}

func TestARequestThatWasTextedIsNeverTextedAgain(t *testing.T) {
	env := testenv.New(t)
	req := ensure(t, env, ana)
	access.NotifyAdmin(ctx, env.Services, req)
	again, _ := access.Get(ctx, env.Services, ana)
	for range 5 {
		env.Advance(2 * time.Hour)
		access.NotifyAdmin(ctx, env.Services, again)
	}
	if n := len(env.SNS.Sent()); n != 1 {
		t.Fatalf("%d texts for one person, want 1", n)
	}
}

func TestAFourthRequestInTheHourIsSuppressedStaysListedAndIsRetriedLater(t *testing.T) {
	env := testenv.New(t)
	people := []string{"a@example.test", "b@example.test", "c@example.test", "d@example.test"}
	for _, p := range people {
		env.Advance(time.Second)
		access.NotifyAdmin(ctx, env.Services, ensure(t, env, p))
	}
	if n := len(env.SNS.Sent()); n != 3 {
		t.Fatalf("%d texts, want 3", n)
	}
	d, _ := access.Get(ctx, env.Services, "d@example.test")
	if d.Notified || d.Status != access.Pending {
		t.Fatalf("the suppressed request is %+v", d)
	}
	list, _, _ := access.List(ctx, env.Services)
	if len(list) != 4 {
		t.Fatalf("%d requests listed, want all 4", len(list))
	}
	if got := env.Emitted(); !strings.Contains(got, `"ApprovalSmsSuppressed":1`) || strings.Count(got, `"ApprovalSmsSent":1`) != 3 {
		t.Errorf("metrics %s", got)
	}

	// Asking again within the hour is suppressed again, and sends nothing.
	access.NotifyAdmin(ctx, env.Services, d)
	if n := len(env.SNS.Sent()); n != 3 {
		t.Fatalf("%d texts after asking again in the same hour", n)
	}
	// In a new window the same person's next ask is texted, because they were never notified.
	env.Advance(time.Hour)
	access.NotifyAdmin(ctx, env.Services, d)
	sent := env.SNS.Sent()
	if len(sent) != 4 || !strings.Contains(sent[3].Message, "d@example.test") {
		t.Fatalf("%d texts, last %+v", len(sent), sent[len(sent)-1])
	}
	if d, _ = access.Get(ctx, env.Services, "d@example.test"); !d.Notified {
		t.Error("the retried request is not marked notified")
	}
}

func TestAFailedTextLeavesTheRequestNotNotifiedAndSpendsTheSlot(t *testing.T) {
	env := testenv.New(t)
	env.SNS.Err = errors.New("AuthorizationError for " + testenv.OwnerPhone)
	req := ensure(t, env, ana)
	access.NotifyAdmin(ctx, env.Services, req)
	if stored, _ := access.Get(ctx, env.Services, ana); stored.Notified {
		t.Fatal("a failed text marked the request notified")
	}
	env.SNS.Err = nil
	for _, p := range []string{"b@example.test", "c@example.test", "d@example.test"} {
		access.NotifyAdmin(ctx, env.Services, ensure(t, env, p))
	}
	if n := len(env.SNS.Sent()); n != 2 {
		t.Fatalf("%d texts: the failed one spent a slot, so two of the three that followed fit", n)
	}
	if strings.Contains(env.Logs(), testenv.OwnerPhone) {
		t.Errorf("the number is in the log: %s", env.Logs())
	}
}

func TestASecretThatIsNotSetUpSendsNoTextAndKeepsTheRequest(t *testing.T) {
	env := testenv.New(t)
	env.Secrets.Put(testenv.SecretID, "REPLACE_WITH_A_PHONE_NUMBER")
	req := ensure(t, env, ana)
	access.NotifyAdmin(ctx, env.Services, req)
	if len(env.SNS.Sent()) != 0 {
		t.Fatal("a text was sent")
	}
	if stored, _ := access.Get(ctx, env.Services, ana); stored == nil || stored.Notified {
		t.Fatalf("stored %+v", stored)
	}
}

func TestOnlyAPendingRequestTextsTheAdmin(t *testing.T) {
	env := testenv.New(t)
	ensure(t, env, ana)
	d, _ := access.Deny(ctx, env.Services, ana)
	access.NotifyAdmin(ctx, env.Services, d.Request)
	if len(env.SNS.Sent()) != 0 {
		t.Fatal("a denied request texted the admin")
	}
}

func TestNeitherTheAddressNorTheNumberIsLoggedAtInfoOrAbove(t *testing.T) {
	env := testenv.New(t)
	for _, p := range []string{ana, bob, "c@example.test", "d@example.test"} {
		access.NotifyAdmin(ctx, env.Services, ensure(t, env, p)) // the fourth is suppressed
	}
	for _, secret := range []string{ana, bob, "d@example.test", testenv.OwnerPhone} {
		if strings.Contains(env.Logs(), secret) || strings.Contains(env.Emitted(), secret) {
			t.Errorf("%s is in the logs or the metrics", secret)
		}
	}
}

// --- what a person can fill the table with -------------------------------------------------------

func storedTTL(t *testing.T, env *testenv.Env, email string) bool {
	t.Helper()
	item, err := env.Table.Get(ctx, "ACCESS", email)
	if err != nil || item == nil {
		t.Fatalf("%v, %v", item, err)
	}
	_, has := item["ttl"]
	return has
}

func TestADecisionRemovesTheTTLSoItIsKeptUntilSomeoneChangesIt(t *testing.T) {
	env := testenv.New(t)
	ensure(t, env, ana)
	ensure(t, env, bob)
	if !storedTTL(t, env, ana) || !storedTTL(t, env, bob) {
		t.Fatal("pending requests have no ttl")
	}
	if _, err := access.Approve(ctx, env.Services, ana); err != nil {
		t.Fatal(err)
	}
	if _, err := access.Deny(ctx, env.Services, bob); err != nil {
		t.Fatal(err)
	}
	if storedTTL(t, env, ana) || storedTTL(t, env, bob) {
		t.Fatal("a decided request still expires")
	}
	// Flipping a decision does not bring the ttl back, and a decision survives the 30 days.
	if _, err := access.Deny(ctx, env.Services, ana); err != nil {
		t.Fatal(err)
	}
	env.Advance(60 * 24 * time.Hour)
	for _, who := range []string{ana, bob} {
		if req, err := access.Get(ctx, env.Services, who); err != nil || req == nil {
			t.Fatalf("%s: %v, %v", who, req, err)
		}
	}
}

func TestAPendingRequestThatExpiredIsAsIfThereWereNone(t *testing.T) {
	env := testenv.New(t)
	first := ensure(t, env, ana)
	env.Advance(30*24*time.Hour - time.Second)
	if req, _ := access.Get(ctx, env.Services, ana); req == nil {
		t.Fatal("the request expired a second early")
	}
	env.Advance(time.Second) // DynamoDB deletes lazily, so the item is still there
	if item, _ := env.Table.Get(ctx, "ACCESS", ana); item == nil {
		t.Fatal("the test needs the expired item to still be stored")
	}
	if req, err := access.Get(ctx, env.Services, ana); req != nil || err != nil {
		t.Fatalf("an expired request was found: %+v, %v", req, err)
	}
	if list, truncated, _ := access.List(ctx, env.Services); len(list) != 0 || truncated {
		t.Fatalf("an expired request is listed: %+v", list)
	}
	for _, decide := range []func(context.Context, *services.Services, string) (access.Decision, error){access.Approve, access.Deny} {
		_, err := decide(ctx, env.Services, ana)
		if e, ok := apperr.As(err); !ok || e.Status != 404 {
			t.Fatalf("deciding an expired request: %v", err)
		}
	}
	if item, _ := env.Table.Get(ctx, "ACCESS", ana); item["status"].(*types.AttributeValueMemberS).Value != "pending" {
		t.Fatal("an expired request was decided")
	}
	// Asking again makes a new request, which replaces the old.
	again, created, err := access.Ensure(ctx, env.Services, ana)
	if err != nil || !created || again.RequestedAt != env.Now() || again.RequestedAt == first.RequestedAt || again.Notified {
		t.Fatalf("%+v, created %v, %v", again, created, err)
	}
	if req, _ := access.Get(ctx, env.Services, ana); req == nil || req.TTL != env.Now()+30*24*3600 {
		t.Fatalf("%+v", req)
	}
}

// pendingRequests makes n pending requests, one a second, as n new addresses would.
func pendingRequests(t *testing.T, env *testenv.Env, n int) {
	t.Helper()
	for i := range n {
		env.Advance(time.Second)
		if _, created, err := access.Ensure(ctx, env.Services, fmt.Sprintf("p%04d@example.test", i)); err != nil || !created {
			t.Fatalf("request %d: created %v, %v", i, created, err)
		}
	}
}

func TestANewAddressOverTheCapOfPendingRequestsIsRefusedAndSavesNothing(t *testing.T) {
	env := testenv.New(t)
	pendingRequests(t, env, access.MaxPending)

	req, created, err := access.Ensure(ctx, env.Services, ana)
	e, ok := apperr.As(err)
	if !ok || e.Status != 429 || e.Code != "too_many_requests" || req != nil || created {
		t.Fatalf("%+v, created %v, %v", req, created, err)
	}
	if item, _ := env.Table.Get(ctx, "ACCESS", ana); item != nil {
		t.Fatalf("a refused address was saved: %v", item)
	}
	// Addresses that already have a request still get it, pending or not.
	again, created, err := access.Ensure(ctx, env.Services, "p0000@example.test")
	if err != nil || created || again.Status != access.Pending {
		t.Fatalf("%+v, created %v, %v", again, created, err)
	}
	// A decision frees a place.
	if _, err := access.Approve(ctx, env.Services, "p0001@example.test"); err != nil {
		t.Fatal(err)
	}
	if _, created, err := access.Ensure(ctx, env.Services, ana); err != nil || !created {
		t.Fatalf("created %v, %v", created, err)
	}
	// An approved address is still answered when the cap is full, and so is a denied one.
	if _, err := access.Deny(ctx, env.Services, "p0002@example.test"); err != nil {
		t.Fatal(err)
	}
	if _, created, err := access.Ensure(ctx, env.Services, "q0000@example.test"); err != nil || !created {
		t.Fatalf("the place that the denial freed was not given: created %v, %v", created, err)
	}
	if _, _, err := access.Ensure(ctx, env.Services, "q0001@example.test"); err == nil {
		t.Fatal("a second new address was let in over the cap")
	}
	for _, who := range []string{"p0001@example.test", "p0002@example.test"} {
		if r, created, err := access.Ensure(ctx, env.Services, who); err != nil || created || r.Status == access.Pending {
			t.Fatalf("%s: %+v, created %v, %v", who, r, created, err)
		}
	}
}

func TestExpiredRequestsDoNotCountTowardTheCap(t *testing.T) {
	env := testenv.New(t)
	pendingRequests(t, env, access.MaxPending)
	env.Advance(31 * 24 * time.Hour)
	if _, created, err := access.Ensure(ctx, env.Services, ana); err != nil || !created {
		t.Fatalf("created %v, %v", created, err)
	}
}

func TestTheListHoldsAtMostTwoHundredPendingFirstAndSaysWhenItIsCut(t *testing.T) {
	env := testenv.New(t)
	// 150 decided requests first, then 300 pending ones, as a busy week might leave them.
	for i := range 150 {
		env.Advance(time.Second)
		addr := fmt.Sprintf("d%04d@example.test", i)
		ensure(t, env, addr)
		decide := access.Approve
		if i%2 == 1 {
			decide = access.Deny
		}
		if _, err := decide(ctx, env.Services, addr); err != nil {
			t.Fatal(err)
		}
	}
	pendingRequests(t, env, 300)

	list, truncated, err := access.List(ctx, env.Services)
	if err != nil || len(list) != access.ListLimit || !truncated {
		t.Fatalf("%d requests, truncated %v, %v", len(list), truncated, err)
	}
	for i, r := range list {
		if r.Status != access.Pending {
			t.Fatalf("request %d is %s: with 300 pending, none that is decided fits", i, r.Status)
		}
		if i > 0 && list[i-1].RequestedAt < r.RequestedAt {
			t.Fatalf("not newest first at %d", i)
		}
	}
	if list[0].Email() != "p0299@example.test" || list[199].Email() != "p0100@example.test" {
		t.Fatalf("the newest 200 pending were not chosen: %s ... %s", list[0].Email(), list[199].Email())
	}
}

func TestWhenTheListIsCutPendingOnesAreKeptOverDecidedOnesThatAreNewer(t *testing.T) {
	env := testenv.New(t)
	pendingRequests(t, env, 30) // the oldest
	for i := range 250 {
		env.Advance(time.Second)
		addr := fmt.Sprintf("d%04d@example.test", i)
		ensure(t, env, addr)
		if _, err := access.Approve(ctx, env.Services, addr); err != nil {
			t.Fatal(err)
		}
	}
	list, truncated, _ := access.List(ctx, env.Services)
	if len(list) != access.ListLimit || !truncated {
		t.Fatalf("%d requests, truncated %v", len(list), truncated)
	}
	pending, decided := 0, 0
	for i, r := range list {
		if r.Status == access.Pending {
			pending++
		} else {
			decided++
		}
		if i > 0 && list[i-1].RequestedAt < r.RequestedAt {
			t.Fatalf("not newest first at %d", i)
		}
	}
	if pending != 30 || decided != 170 {
		t.Fatalf("%d pending and %d decided: every pending request must be in the list, the newest decided ones fill the rest", pending, decided)
	}
}

func TestAListThatFitsIsNotTruncated(t *testing.T) {
	env := testenv.New(t)
	pendingRequests(t, env, access.ListLimit-1)
	ensure(t, env, ana)
	if _, err := access.Approve(ctx, env.Services, ana); err != nil {
		t.Fatal(err)
	}
	list, truncated, _ := access.List(ctx, env.Services)
	if len(list) != access.ListLimit || truncated {
		t.Fatalf("%d requests, truncated %v: exactly the limit is not cut", len(list), truncated)
	}
	ensure(t, env, bob)
	if list, truncated, _ = access.List(ctx, env.Services); len(list) != access.ListLimit || !truncated {
		t.Fatalf("%d requests, truncated %v", len(list), truncated)
	}
}

// --- the claim on a request, so one person texts the admin once -----------------------------------------

func TestRequestsAtTheSameMomentForOneAddressSendOneTextAndSpendOneSlot(t *testing.T) {
	env := testenv.New(t)
	req := ensure(t, env, ana) // every call below has this copy, in which notified is still false
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			access.NotifyAdmin(ctx, env.Services, req)
		}()
	}
	wg.Wait()
	if n := len(env.SNS.Sent()); n != 1 {
		t.Fatalf("%d texts for one request at the same moment, want 1", n)
	}
	item, _ := env.Table.Get(ctx, "LIMIT#approval-sms", "LIMIT")
	if got := item["count"].(*types.AttributeValueMemberN).Value; got != "1" {
		t.Fatalf("%s slots spent, want 1", got)
	}
	if stored, _ := access.Get(ctx, env.Services, ana); !stored.Notified {
		t.Fatal("the request is not marked notified")
	}
	if got := strings.Count(env.Emitted(), `"ApprovalSmsSent":1`); got != 1 {
		t.Fatalf("ApprovalSmsSent counted %d times", got)
	}
}

func TestAClaimIsPutBackWhenThereIsNoSlotOrTheTextFails(t *testing.T) {
	env := testenv.New(t)
	for _, p := range []string{"a@example.test", "b@example.test", "c@example.test"} {
		access.NotifyAdmin(ctx, env.Services, ensure(t, env, p))
	}
	// No slot left: the claim on the fourth is released, so a later ask can try again.
	d := ensure(t, env, "d@example.test")
	access.NotifyAdmin(ctx, env.Services, d)
	if stored, _ := access.Get(ctx, env.Services, "d@example.test"); stored.Notified {
		t.Fatal("a request with no slot stayed claimed")
	}
	// A failed publish: released as well.
	env.Advance(time.Hour)
	env.SNS.Err = errors.New("boom")
	access.NotifyAdmin(ctx, env.Services, d)
	if stored, _ := access.Get(ctx, env.Services, "d@example.test"); stored.Notified {
		t.Fatal("a request whose text failed stayed claimed")
	}
	// And it works the time after.
	env.SNS.Err = nil
	access.NotifyAdmin(ctx, env.Services, d)
	if stored, _ := access.Get(ctx, env.Services, "d@example.test"); !stored.Notified || len(env.SNS.Sent()) != 4 {
		t.Fatalf("notified %v after %d texts", stored.Notified, len(env.SNS.Sent()))
	}
}

func TestADecidedRequestIsNotClaimed(t *testing.T) {
	env := testenv.New(t)
	req := ensure(t, env, ana)
	if _, err := access.Approve(ctx, env.Services, ana); err != nil {
		t.Fatal(err)
	}
	access.NotifyAdmin(ctx, env.Services, req) // a copy that still says pending
	if len(env.SNS.Sent()) != 0 {
		t.Fatal("a text went out for a request that was decided")
	}
	if item, _ := env.Table.Get(ctx, "LIMIT#approval-sms", "LIMIT"); item != nil {
		t.Fatal("a slot was spent for a request that was decided")
	}
}
