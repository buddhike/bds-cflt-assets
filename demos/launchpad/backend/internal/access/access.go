// Package access is the requests for access that people on an allowed domain make, and the admin's decisions.
//
// A request is one item, `ACCESS` / `<address>`. Its `status` is the one source of truth for whether a
// person who is not the admin may use Launchpad. See "Approval requests" in docs/specs/001_design.md.
package access

import (
	"context"
	"errors"
	"sort"

	"launchpad/internal/apperr"
	"launchpad/internal/db"
	"launchpad/internal/limiter"
	"launchpad/internal/services"
	"launchpad/internal/sms"
)

// The partition of the requests. An item's sort key is the normalised address.
const PK = "ACCESS"

// The limits on requests. A person on an allowed domain can make a request for any address on it, so what
// they can fill the table with is bounded.
const (
	// PendingTTLSeconds is how long a pending request is kept: 30 days from when it was made. An approval or a
	// denial removes the ttl, so a decision is kept until someone changes it.
	PendingTTLSeconds = 30 * 24 * 3600
	// MaxPending is how many requests may be pending at once. A new address over it is refused with a 429
	// too_many_requests and saves nothing. An address that already has a request still gets its answer. The
	// count is not atomic with the write, so requests at the same moment can go over it by a few.
	MaxPending = 500
	// ListLimit is how many requests the admin's list holds. Pending ones come first when there are more.
	ListLimit = 200
)

// The statuses of a request.
const (
	Pending  = "pending"
	Approved = "approved"
	Denied   = "denied"
)

// Request is the stored item. The address is its sort key.
type Request struct {
	PK     string `dynamodbav:"pk"`
	SK     string `dynamodbav:"sk"`
	Status string `dynamodbav:"status"`
	// RequestedAt is when the first request was made. DecidedAt is absent, so zero, while it is pending.
	RequestedAt int64 `dynamodbav:"requestedAt"`
	DecidedAt   int64 `dynamodbav:"decidedAt,omitempty"`
	// Notified is whether a text to the admin was published for the request. It stays false when the
	// text was suppressed by the budget or failed.
	Notified bool `dynamodbav:"notified"`
	// TTL is when a pending request expires. It is absent once the request is decided.
	TTL int64 `dynamodbav:"ttl,omitempty"`
}

// expired is whether a pending request has outlived its ttl. DynamoDB deletes an expired item lazily, so a
// read must still look.
func (r *Request) expired(now int64) bool {
	return r.Status == Pending && r.TTL != 0 && r.TTL <= now
}

// Email is the address the request is for.
func (r *Request) Email() string { return r.SK }

// Entry is one request as the admin's page lists it.
type Entry struct {
	Email       string `json:"email"`
	Status      string `json:"status"`
	RequestedAt int64  `json:"requestedAt"`
	// DecidedAt is null while the request is pending.
	DecidedAt *int64 `json:"decidedAt"`
}

// Entry is the request as the page sees it.
func (r *Request) Entry() Entry {
	e := Entry{Email: r.SK, Status: r.Status, RequestedAt: r.RequestedAt}
	if r.DecidedAt != 0 {
		decided := r.DecidedAt
		e.DecidedAt = &decided
	}
	return e
}

// Get is the request for an address, or nil. A pending request that has expired is nil.
func Get(ctx context.Context, svc *services.Services, email string) (*Request, error) {
	req, err := db.GetAs[Request](ctx, svc.DB, PK, email)
	if err != nil || req == nil || req.expired(svc.Now()) {
		return nil, err
	}
	return req, nil
}

func tooManyPending() error {
	return apperr.New(429, "too_many_requests", "Too many people are waiting for approval. Try again later")
}

// countPending is how many requests are pending now.
func countPending(ctx context.Context, svc *services.Services) (int, error) {
	all, err := db.QueryAs[Request](ctx, svc.DB, PK, "")
	if err != nil {
		return 0, err
	}
	now, n := svc.Now(), 0
	for i := range all {
		if all[i].Status == Pending && !all[i].expired(now) {
			n++
		}
	}
	return n, nil
}

// Ensure returns the request for an address, creating it as pending if there is none. created says
// whether this call made it. The creation is a conditional write, so two calls at the same moment make one.
//
// An address that already has a request gets it, whatever the number of pending requests. A new one is a
// 429 too_many_requests, and saves nothing, when MaxPending are waiting. A pending request that expired is
// as if there were none.
func Ensure(ctx context.Context, svc *services.Services, email string) (req *Request, created bool, err error) {
	for range 3 {
		now := svc.Now()
		stored, err := db.GetAs[Request](ctx, svc.DB, PK, email)
		if err != nil {
			return nil, false, err
		}
		if stored != nil && !stored.expired(now) {
			return stored, false, nil
		}
		pending, err := countPending(ctx, svc)
		if err != nil {
			return nil, false, err
		}
		if pending >= MaxPending {
			return nil, false, tooManyPending()
		}
		fresh := &Request{PK: PK, SK: email, Status: Pending, RequestedAt: now, Notified: false, TTL: now + PendingTTLSeconds}
		cond := db.Cond(db.Absent("pk"))
		if stored != nil {
			// The old one expired and is still there. Replace it, if nobody else has.
			cond = db.And(db.Equal("status", Pending), db.Equal("ttl", stored.TTL))
		}
		err = db.PutAs(ctx, svc.DB, fresh, cond)
		if err == nil {
			return fresh, true, nil
		}
		if !errors.Is(err, db.ErrConditionFailed) {
			return nil, false, err
		}
		// Somebody else made it between the read and the write. Look again.
	}
	return nil, false, errors.New("a request kept changing while it was being created")
}

// List is the requests the admin's page shows, newest first, and whether there were more than ListLimit. Requests
// made in the same second are in address order. A pending request that expired is not in it.
//
// When there are more than ListLimit, the pending ones are chosen first, newest first, then the decided ones
// fill what is left. The list is then ordered newest first as a whole.
func List(ctx context.Context, svc *services.Services) (requests []Request, truncated bool, err error) {
	all, err := db.QueryAs[Request](ctx, svc.DB, PK, "")
	if err != nil {
		return nil, false, err
	}
	now := svc.Now()
	var pending, decided []Request
	for _, r := range all {
		switch {
		case r.expired(now):
		case r.Status == Pending:
			pending = append(pending, r)
		default:
			decided = append(decided, r)
		}
	}
	newestFirst := func(list []Request) {
		sort.SliceStable(list, func(i, j int) bool {
			if list[i].RequestedAt != list[j].RequestedAt {
				return list[i].RequestedAt > list[j].RequestedAt
			}
			return list[i].SK < list[j].SK
		})
	}
	newestFirst(pending)
	newestFirst(decided)
	if len(pending) > ListLimit {
		pending, decided, truncated = pending[:ListLimit], nil, true
	} else if room := ListLimit - len(pending); len(decided) > room {
		decided, truncated = decided[:room], true
	}
	requests = append(pending, decided...)
	newestFirst(requests)
	return requests, truncated, nil
}

// Decision is the outcome of an approve or a deny.
type Decision struct {
	Request *Request
	// Changed is false when the request already had that status: the call was a no-op and must send nothing.
	Changed bool
}

// Approve sets a request approved, from pending or denied.
func Approve(ctx context.Context, svc *services.Services, email string) (Decision, error) {
	return decide(ctx, svc, email, Approved, Pending, Denied)
}

// Deny sets a request denied, from pending or approved. Access ends at once, since the status is read on every request.
func Deny(ctx context.Context, svc *services.Services, email string) (Decision, error) {
	return decide(ctx, svc, email, Denied, Pending, Approved)
}

func decide(ctx context.Context, svc *services.Services, email, to string, from ...string) (Decision, error) {
	// A request that expired is as good as none, though DynamoDB may not have deleted it yet.
	current, err := Get(ctx, svc, email)
	if err != nil {
		return Decision{}, err
	}
	if current == nil {
		return Decision{}, apperr.NotFound("There is no request from that address")
	}
	fromValues := make([]any, len(from))
	for i, f := range from {
		fromValues[i] = f
	}
	// A decision keeps the request until someone changes it, so it has no ttl any more.
	updated, err := db.UpdateAs[Request](ctx, svc.DB, PK, email,
		db.Update{Set: map[string]any{"status": to, "decidedAt": svc.Now()}, Remove: []string{"ttl"}},
		db.OneOf("status", fromValues...))
	if err == nil {
		return Decision{Request: updated, Changed: true}, nil
	}
	if !errors.Is(err, db.ErrConditionFailed) {
		return Decision{}, err
	}
	// Either it already has the status asked for, or it changed since it was read.
	current, err = Get(ctx, svc, email)
	if err != nil {
		return Decision{}, err
	}
	if current == nil {
		return Decision{}, apperr.NotFound("There is no request from that address")
	}
	if current.Status == to {
		return Decision{Request: current}, nil
	}
	return Decision{}, apperr.Conflict("request_changed", "The request changed while it was being decided. Try again")
}

// --- the text to the admin --------------------------------------------------

const (
	// SMSPerWindow is how many approval texts may go out in one window, for all requests together.
	SMSPerWindow = 3
	// WindowSeconds is how long a window lasts. It opens at the first text and does not slide.
	WindowSeconds = limiter.Window

	smsBudget = "approval-sms"
)

// TakeSlot takes one of the budget of approval texts, and says whether there was one. The budget is
// SMSPerWindow in a window of WindowSeconds, which opens at the first text. It is the item LIMIT#approval-sms.
func TakeSlot(ctx context.Context, svc *services.Services) (bool, error) {
	return limiter.Take(ctx, svc, smsBudget, SMSPerWindow)
}

// NotifyAdmin texts the admin that a pending request is waiting, if it has not been texted and the budget
// allows. It never fails the caller: the request is recorded whatever happens to the text.
//
// The request is claimed first, with a conditional write that sets notified from false to true, so requests at
// the same moment for one address send one text and spend one slot. The claim is put back if the budget has
// no slot or the text fails to publish, so a later ask tries again:
//
//   - A request that was texted is never texted again, so one person cannot text the admin twice.
//   - A request that finds no slot is suppressed. It stays pending and not notified, so it is listed, and
//     a later ask retries it.
//   - A text that fails to publish leaves it not notified. The slot is spent.
//
// If the function ends between the claim and the text, the request stays claimed and is not retried. It is still
// listed, and the admin sees it on the page. Neither the address nor the number is logged.
func NotifyAdmin(ctx context.Context, svc *services.Services, req *Request) {
	if req.Notified || req.Status != Pending {
		return
	}
	claimed, err := setNotified(ctx, svc, req.SK, false, true, db.Equal("status", Pending))
	if err != nil {
		svc.Log.Error("Could not claim a request to text the admin about it", "error", err)
		return
	}
	if !claimed {
		return // another request got there first, or it was decided
	}
	release := func() {
		if _, err := setNotified(ctx, svc, req.SK, true, false, nil); err != nil {
			svc.Log.Error("Could not release a request that was not texted", "error", err)
		}
	}
	ok, err := TakeSlot(ctx, svc)
	if err != nil {
		svc.Log.Error("Could not check the budget of approval texts", "error", err)
		release()
		return
	}
	if !ok {
		svc.Metrics.Count("ApprovalSmsSuppressed")
		svc.Log.Info("An approval text was held back: the budget for this hour is used")
		release()
		return
	}
	if err := sms.SendApprovalNotice(ctx, svc, req.SK); err != nil {
		// sms logs why. The slot is spent and the request is not notified.
		svc.Log.Warn("The admin was not texted about a request")
		release()
		return
	}
	svc.Metrics.Count("ApprovalSmsSent")
}

// setNotified changes notified from one value to the other, and says whether it did. extra is a further
// condition, or nil.
func setNotified(ctx context.Context, svc *services.Services, email string, from, to bool, extra db.Cond) (bool, error) {
	cond := db.Cond(db.Equal("notified", from))
	if extra != nil {
		cond = db.And(cond, extra)
	}
	_, err := svc.DB.Update(ctx, PK, email, db.Update{Set: map[string]any{"notified": to}}, cond)
	if errors.Is(err, db.ErrConditionFailed) {
		return false, nil
	}
	return err == nil, err
}
