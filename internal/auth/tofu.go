package auth

import (
	"context"
	"errors"

	"github.com/ryakel/skulid/internal/db"
)

var ErrOwnerMismatch = errors.New("owner mismatch")

type TOFU struct {
	settings *db.SettingRepo
}

func NewTOFU(settings *db.SettingRepo) *TOFU { return &TOFU{settings: settings} }

// Claim reserves ownership before account persistence. A storage failure
// after this commit allows only the same identity to retry.
func (t *TOFU) Claim(ctx context.Context, googleSub, email string) error {
	if googleSub == "" || email == "" {
		return errors.New("incomplete owner identity")
	}
	claimed, err := t.settings.ClaimOwner(ctx, googleSub, email)
	if err != nil {
		return err
	}
	if !claimed {
		return ErrOwnerMismatch
	}
	return nil
}

// VerifyOwner checks that the active session belongs to the recorded owner.
func (t *TOFU) VerifyOwner(ctx context.Context, googleSub string) (bool, error) {
	storedSub, ok, err := t.settings.Get(ctx, db.SettingOwnerGoogleSub)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	return storedSub == googleSub, nil
}

func (t *TOFU) OwnerEmail(ctx context.Context) (string, error) {
	v, _, err := t.settings.Get(ctx, db.SettingOwnerEmail)
	return v, err
}
