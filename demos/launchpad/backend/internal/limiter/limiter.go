// Package limiter is a budget shared by every request: so many uses in a fixed window.
//
// The budgets are the approval texts to the admin (3 an hour) and the sign-in emails (60 an hour). Each is one item,
// `LIMIT#<name>` / `LIMIT`, with the time its window opened and the number of uses in it.
package limiter

import (
	"context"
	"errors"

	"launchpad/internal/db"
	"launchpad/internal/services"
)

const (
	// Window is how long a window lasts, in seconds. It opens at the first use after the last one ended and does not slide.
	Window = 3600

	pkPrefix = "LIMIT#"
	sk       = "LIMIT"
)

type item struct {
	PK        string `dynamodbav:"pk"`
	SK        string `dynamodbav:"sk"`
	HourStart int64  `dynamodbav:"hourStart"`
	Count     int64  `dynamodbav:"count"`
}

// Take takes one use of the budget called name, which is perWindow uses in a window of Window seconds, and says
// whether there was one. The window opens at the first use and does not slide, so perWindow uses at the end of one
// window and perWindow at the start of the next can come close together.
//
// The use is taken with a conditional write, so requests at the same moment cannot take more than perWindow
// between them. It works the same on db.Memory and on DynamoDB.
func Take(ctx context.Context, svc *services.Services, name string, perWindow int64) (bool, error) {
	pk := pkPrefix + name
	// A request looks again each time another one changed the item first. At most perWindow writes succeed in a
	// window, and one more opens it, so a request loses at most that many times and perWindow+3 looks are enough.
	for range perWindow + 3 {
		now := svc.Now()
		current, err := db.GetAs[item](ctx, svc.DB, pk, sk)
		if err != nil {
			return false, err
		}
		var applied error
		switch {
		case current == nil:
			// No window yet: open one, with this use as its first.
			applied = db.PutAs(ctx, svc.DB, item{PK: pk, SK: sk, HourStart: now, Count: 1}, db.Absent("pk"))
		case now-current.HourStart >= Window:
			// The window is over. The next use opens a new one, if no other request already did.
			applied = db.PutAs(ctx, svc.DB, item{PK: pk, SK: sk, HourStart: now, Count: 1}, db.Equal("hourStart", current.HourStart))
		case current.Count >= perWindow:
			return false, nil
		default:
			_, applied = svc.DB.Update(ctx, pk, sk,
				db.Update{Add: map[string]int64{"count": 1}},
				db.And(db.Equal("hourStart", current.HourStart), db.Less("count", perWindow)))
		}
		if applied == nil {
			return true, nil
		}
		if !errors.Is(applied, db.ErrConditionFailed) {
			return false, applied
		}
		// Another request changed the item between the read and the write. Look again.
	}
	return false, errors.New("could not take a use of the budget: it kept changing")
}
