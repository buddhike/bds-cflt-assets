// Package users is the user store.
//
// There are two roles. The admin is the owner, whose address is the SuperUserEmail setting. They
// sign in with a code sent to one phone number, and their address names their saved credentials and
// the demos they launch. A user is anyone else the admin approved, on an allowed domain, who signs in
// with a code sent to their address. A profile's role is for display: the role of a request is worked
// out from the session's address on every request (see auth.SessionUser).
package users

import (
	"context"
	"errors"

	"launchpad/internal/db"
	"launchpad/internal/services"
)

// The roles.
const (
	Admin = "admin"
	// Member is the role of an approved person who is not the admin. Its value is "user".
	Member = "user"
)

// User is a profile. Only the fields tagged for JSON reach the browser.
type User struct {
	PK        string `dynamodbav:"pk" json:"-"`
	SK        string `dynamodbav:"sk" json:"-"`
	Email     string `dynamodbav:"email" json:"email"`
	Role      string `dynamodbav:"role" json:"role"`
	CreatedAt int64  `dynamodbav:"createdAt" json:"createdAt"`
}

// PK is the partition key of a user's items.
func PK(email string) string { return "USER#" + email }

// Get returns the profile, or nil.
func Get(ctx context.Context, svc *services.Services, email string) (*User, error) {
	return db.GetAs[User](ctx, svc.DB, PK(email), "PROFILE")
}

// EnsureOwner returns the owner's profile, creating it on their first sign-in.
func EnsureOwner(ctx context.Context, svc *services.Services) (*User, error) {
	email := svc.Settings.SuperUserEmail
	user := &User{PK: PK(email), SK: "PROFILE", Email: email, Role: Admin, CreatedAt: svc.Now()}
	err := db.PutAs(ctx, svc.DB, user, db.Absent("pk"))
	if errors.Is(err, db.ErrConditionFailed) {
		existing, err := Get(ctx, svc, email)
		if err != nil {
			return nil, err
		}
		if existing == nil {
			return nil, errors.New("the owner's profile vanished while it was being created")
		}
		// Whoever SuperUserEmail names is the admin, whatever an older profile of theirs says.
		existing.Role = Admin
		return existing, nil
	}
	if err != nil {
		return nil, err
	}
	svc.Metrics.Count("UserRegistered")
	return user, nil
}

// EnsureMember returns the profile of an approved person, creating it with the role user on their first
// sign-in. The address must already be normalised and approved: this only stores the profile.
func EnsureMember(ctx context.Context, svc *services.Services, email string) (*User, error) {
	user := &User{PK: PK(email), SK: "PROFILE", Email: email, Role: Member, CreatedAt: svc.Now()}
	err := db.PutAs(ctx, svc.DB, user, db.Absent("pk"))
	if errors.Is(err, db.ErrConditionFailed) {
		existing, err := Get(ctx, svc, email)
		if err != nil {
			return nil, err
		}
		if existing == nil {
			return nil, errors.New("a profile vanished while it was being created")
		}
		return existing, nil
	}
	if err != nil {
		return nil, err
	}
	svc.Metrics.Count("UserRegistered")
	return user, nil
}
