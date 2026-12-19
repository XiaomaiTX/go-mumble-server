package mumble

import (
	"context"
	"errors"

	"github.com/dchote/go-mumble-server/internal/acl"
	"github.com/dchote/go-mumble-server/internal/auth"
	"github.com/dchote/go-mumble-server/internal/database/models"
	"github.com/dchote/go-mumble-server/internal/identity"
	pkgmumble "github.com/dchote/go-mumble-server/pkg/mumble"
	"gorm.io/gorm"
)

// localAuthority preserves standalone behavior behind the same boundary used
// by production external authentication.
type localAuthority struct{ server *Server }

func (a *localAuthority) External() bool { return false }

func (a *localAuthority) Authenticate(ctx context.Context, req identity.AuthenticateRequest) (identity.AuthenticateResult, error) {
	server := a.server
	var apiUserID uint
	if server.cfg.ServerPassword != "" {
		if req.Password != server.cfg.ServerPassword {
			id, hash, _, found := server.users.LookupAPIUser(req.Username)
			if !found || !auth.ComparePassword(hash, req.Password) {
				return identity.AuthenticateResult{Decision: identity.DecisionDeny}, nil
			}
			apiUserID = uint(id)
		}
	} else if req.Password != "" {
		id, hash, _, found := server.users.LookupAPIUser(req.Username)
		if found {
			if !auth.ComparePassword(hash, req.Password) {
				return identity.AuthenticateResult{Decision: identity.DecisionDeny}, nil
			}
			apiUserID = uint(id)
		}
	}
	userID := uint32(0)
	if apiUserID != 0 {
		userID = acl.MakeAPIUserID(apiUserID)
	} else {
		row, err := server.registeredUsers.LookupActiveByName(ctx, req.Username)
		switch {
		case err == nil:
			if row.UserID <= 0 || !registeredUserCredentialsValid(row.PasswordHash, row.CertHash, req.Password, req.CertificateHash) {
				return identity.AuthenticateResult{Decision: identity.DecisionDeny}, nil
			}
			userID = uint32(row.UserID)
		case errors.Is(err, gorm.ErrRecordNotFound):
			// An open server may still admit this name as a guest, not as the retired identity.
		default:
			return identity.AuthenticateResult{}, err
		}
	}
	if req.Username == pkgmumble.SuperUserName && userID == 0 {
		return identity.AuthenticateResult{Decision: identity.DecisionDeny}, nil
	}
	return identity.AuthenticateResult{Decision: identity.DecisionAllow, Identity: identity.Identity{Eligible: true, UserID: userID, Name: req.Username}}, nil
}

func (a *localAuthority) Resolve(ctx context.Context, req identity.ResolveRequest) ([]identity.Identity, error) {
	result := make([]identity.Identity, 0, len(req.UserIDs)+len(req.Names))
	for _, userID := range req.UserIDs {
		if userID == 0 {
			continue // live guest and stable registered identities are different namespaces
		}
		name, err := a.localNameForID(ctx, userID)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if name != "" {
			result = append(result, identity.Identity{Eligible: true, UserID: userID, Name: name})
		}
	}
	if len(req.Names) == 0 {
		return result, nil
	}
	rows, err := a.server.registeredUsers.List(ctx)
	if err != nil {
		return nil, err
	}
	var apiUsers []models.User
	if err := a.server.db.WithContext(ctx).Select("id", "username").Find(&apiUsers).Error; err != nil {
		return nil, err
	}
	wanted := make(map[string]bool, len(req.Names))
	for _, name := range req.Names {
		wanted[foldDirectoryName(name)] = true
	}
	matches := make(map[string]identity.Identity, len(wanted))
	add := func(userID uint32, name string) {
		if userID == 0 || name == "" {
			return
		}
		key := foldDirectoryName(name)
		if wanted[key] {
			addFoldedIdentity(matches, key, identity.Identity{Eligible: true, UserID: userID, Name: name})
		}
	}
	for _, row := range rows {
		if row.UserID > 0 {
			add(uint32(row.UserID), row.Name)
		}
	}
	for _, row := range apiUsers {
		if row.ID <= uint(acl.APIUserIDMask) {
			add(acl.MakeAPIUserID(row.ID), row.Username)
		}
	}
	for _, name := range req.Names {
		if item := matches[foldDirectoryName(name)]; item.Eligible {
			result = append(result, item)
		}
	}
	return result, nil
}

func (a *localAuthority) localNameForID(ctx context.Context, userID uint32) (string, error) {
	if acl.IsAPIUserID(userID) {
		dbID := acl.APIUserIDToDBID(userID)
		if dbID == 0 {
			return "", gorm.ErrRecordNotFound
		}
		var row models.User
		err := a.server.db.WithContext(ctx).Select("username").First(&row, dbID).Error
		return row.Username, err
	}
	row, err := a.server.registeredUsers.LookupActiveByID(ctx, userID)
	return row.Name, err
}
