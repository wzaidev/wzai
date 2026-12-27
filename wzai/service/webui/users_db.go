package webui

import (
	"errors"

	"github.com/wzai/wzai/internal/accounts"
	dbmodel "github.com/wzai/wzai/internal/db"
)

// dbUserToLegacy converts a DB account row to the legacy webui User shape.
func dbUserToLegacy(u *dbmodel.User) *User {
	if u == nil {
		return nil
	}
	return &User{
		Name:         u.Username,
		PasswordHash: u.PasswordHash,
		Group:        u.GroupName,
		CreatedAt:    u.CreatedAt,
	}
}

func (m *userManager) bindingsFor(userID uint) []SocialBinding {
	rows, err := m.db.ListIMIdentities(userID)
	if err != nil {
		return nil
	}
	out := make([]SocialBinding, 0, len(rows))
	for _, r := range rows {
		out = append(out, SocialBinding{
			Adapter: r.Platform, UserID: r.IMUserID, Nickname: r.Nickname, BoundAt: r.BoundAt,
		})
	}
	return out
}

// mapAccountErr translates internal/accounts sentinel errors to the legacy
// webui error values so existing handlers and tests keep working.
func mapAccountErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, accounts.ErrUserExists):
		return ErrUserExists
	case errors.Is(err, accounts.ErrUserNotFound), errors.Is(err, accounts.ErrNotFound):
		return ErrUserNotFound
	case errors.Is(err, accounts.ErrBadCredentials), errors.Is(err, accounts.ErrUserDisabled), errors.Is(err, accounts.ErrUserPending):
		return ErrBadCredentials
	case errors.Is(err, accounts.ErrGroupNotFound):
		return ErrGroupNotFound
	case errors.Is(err, accounts.ErrGroupInUse):
		return ErrGroupInUse
	case errors.Is(err, accounts.ErrRootImmutable):
		return ErrRootImmutable
	case errors.Is(err, accounts.ErrTokenInvalid), errors.Is(err, accounts.ErrTokenExpired), errors.Is(err, accounts.ErrTokenUsed), errors.Is(err, accounts.ErrInviteInvalid), errors.Is(err, accounts.ErrInviteExhausted):
		return ErrCodeInvalid
	case errors.Is(err, accounts.ErrIdentityBound):
		return ErrAlreadyBound
	default:
		return err
	}
}
