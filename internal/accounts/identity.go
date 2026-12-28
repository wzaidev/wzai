package accounts

import (
	"fmt"
	"strings"

	"github.com/maibot/maibot/internal/db"
)

// CanonicalIMIdentity normalizes an adapter/platform/user-id tuple the same
// way the webui identity resolver does: platform is lowercased and a leading
// "<platform>:" prefix is stripped from the user id.
func CanonicalIMIdentity(platform, userID string) (string, string) {
	platform = strings.ToLower(strings.TrimSpace(platform))
	imUserID := strings.TrimSpace(userID)
	if platform != "" && imUserID != "" {
		if idx := strings.IndexByte(imUserID, ':'); idx > 0 && strings.EqualFold(strings.TrimSpace(imUserID[:idx]), platform) {
			if rest := strings.TrimSpace(imUserID[idx+1:]); rest != "" {
				imUserID = rest
			}
		}
	}
	return platform, imUserID
}

// ResolveCanonicalIM resolves an IM identity to its canonical wzai account,
// trying normalized platform and user-id variants. Multiple identities of the
// same wzai account therefore share one canonical user.
func (s *Service) ResolveCanonicalIM(platform, userID string) (*db.User, *db.IMIdentity, error) {
	if s == nil {
		return nil, nil, ErrNotFound
	}
	platforms := dedupeStrings([]string{strings.TrimSpace(platform), strings.ToLower(strings.TrimSpace(platform))})
	canonP, canonU := CanonicalIMIdentity(platform, userID)
	rawU := strings.TrimSpace(userID)
	uids := dedupeStrings([]string{canonU, rawU})
	var lastErr error = ErrNotFound
	for _, p := range platforms {
		if p == "" {
			continue
		}
		for _, uid := range uids {
			if uid == "" {
				continue
			}
			ident, err := s.FindIMIdentity(p, uid)
			if err == nil {
				u, uerr := s.GetUserByID(ident.UserID)
				if uerr != nil {
					return nil, nil, uerr
				}
				return u, ident, nil
			}
			if err != ErrNotFound {
				lastErr = err
			}
		}
	}
	_ = canonP
	return nil, nil, lastErr
}

func dedupeStrings(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]struct{}{}
	for _, v := range in {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// CanonicalUserKey returns the stable per-account identifier used to share
// private sessions/memory across IM platforms within one agent.
func CanonicalUserKey(u *db.User) string {
	if u == nil || u.ID == 0 {
		return ""
	}
	return fmt.Sprintf("wzai:%d", u.ID)
}

// EffectiveAgentRole resolves the bound IM identity to its canonical wzai
// account and returns that account's effective role on agentID:
// root -> owner, agent owner -> owner, admin -> admin, viewer/member -> "".
func (s *Service) EffectiveAgentRole(agentID uint, platform, imUserID string) (*db.User, string, string, error) {
	if s == nil {
		return nil, "", "", ErrNotFound
	}
	u, _, err := s.ResolveCanonicalIM(platform, imUserID)
	if err != nil {
		return nil, "", "", err
	}
	if u.Disabled || u.Status == StatusPending || u.Status == StatusRejected {
		return u, "", "", ErrForbidden
	}
	if u.IsRoot {
		return u, RoleOwner, "root", nil
	}
	if agentID != 0 {
		if _, role, rerr := s.GetAgentRole(agentID, u.ID, false); rerr == nil {
			return u, role, "agent_" + role, nil
		}
	}
	return u, "", "account", nil
}
