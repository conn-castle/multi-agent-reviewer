package management

import (
	"context"
	"errors"
)

// AuthorizePaid checks only numeric identity and the current grant generation.
// It is exposed through an IAM-only Lambda, never an HTTP route.
func AuthorizePaid(ctx context.Context, c Config, store Store, id int64) (bool, error) {
	if !c.Valid() || id <= 0 {
		return false, nil
	}
	_, err := (Handler{Store: store}).grant(ctx, c, User{ID: id})
	if errors.Is(err, ErrMissing) {
		return false, nil
	}
	return err == nil, err
}

type PaidAuthorization struct {
	SenderID int64 `json:"sender_id"`
}
type PaidAuthorizationResult struct {
	Allowed bool `json:"allowed"`
}
