package messages

import (
	"errors"
	"math"

	"github.com/dchote/go-mumble-server/pkg/mumble/protocol/wire"
)

// UserList (type 18) lists or updates registered accounts. An empty list is a
// query; an entry without a name unregisters that user.
type UserList struct {
	Users []UserListUser
}

// UserListUser is the nested proto2 User record. Has* distinguish an omitted
// field from an explicit zero or empty string; nonzero values also marshal.
type UserListUser struct {
	UserID         uint32
	HasUserID      bool
	Name           string
	HasName        bool
	LastSeen       string
	HasLastSeen    bool
	LastChannel    uint32
	HasLastChannel bool
}

var errMissingUserListID = errors.New("UserList.User missing required user_id")

func (m *UserList) Marshal() ([]byte, error) {
	var b []byte
	for _, user := range m.Users {
		if !user.HasUserID && user.UserID == 0 {
			return nil, errMissingUserListID
		}
		nested := wire.AppendVarint(wire.AppendTag(nil, 1, wire.WireVarint), uint64(user.UserID))
		if user.HasName || user.Name != "" {
			nested = wire.AppendString(nested, 2, user.Name)
		}
		if user.HasLastSeen || user.LastSeen != "" {
			nested = wire.AppendString(nested, 3, user.LastSeen)
		}
		if user.HasLastChannel || user.LastChannel != 0 {
			nested = wire.AppendVarint(wire.AppendTag(nested, 4, wire.WireVarint), uint64(user.LastChannel))
		}
		b = wire.AppendBytes(b, 1, nested)
	}
	return b, nil
}

func (m *UserList) Unmarshal(b []byte) error {
	var out UserList
	for len(b) > 0 {
		field, kind, n, err := wire.ReadTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		if field == 1 {
			if kind != wire.WireLengthDelimited {
				return wire.ErrInvalidTag
			}
			user, n, err := wire.ReadLengthDelimited(b)
			if err != nil {
				return err
			}
			entry, err := unmarshalUserListUser(user)
			if err != nil {
				return err
			}
			out.Users = append(out.Users, entry)
			b = b[n:]
		} else {
			n, err := wire.SkipField(b, kind)
			if err != nil {
				return err
			}
			b = b[n:]
		}
	}
	*m = out
	return nil
}

func unmarshalUserListUser(b []byte) (UserListUser, error) {
	var user UserListUser
	for len(b) > 0 {
		field, kind, n, err := wire.ReadTag(b)
		if err != nil {
			return UserListUser{}, err
		}
		b = b[n:]
		switch field {
		case 1, 4:
			if kind != wire.WireVarint {
				return UserListUser{}, wire.ErrInvalidTag
			}
			v, n, err := wire.ReadVarint(b)
			if err != nil {
				return UserListUser{}, err
			}
			if n > 5 || v > math.MaxUint32 {
				return UserListUser{}, wire.ErrInvalidTag
			}
			if field == 1 {
				user.UserID, user.HasUserID = uint32(v), true
			} else {
				user.LastChannel, user.HasLastChannel = uint32(v), true
			}
			b = b[n:]
		case 2, 3:
			if kind != wire.WireLengthDelimited {
				return UserListUser{}, wire.ErrInvalidTag
			}
			v, n, err := wire.ReadLengthDelimited(b)
			if err != nil {
				return UserListUser{}, err
			}
			if field == 2 {
				user.Name, user.HasName = string(v), true
			} else {
				user.LastSeen, user.HasLastSeen = string(v), true
			}
			b = b[n:]
		default:
			n, err := wire.SkipField(b, kind)
			if err != nil {
				return UserListUser{}, err
			}
			b = b[n:]
		}
	}
	if !user.HasUserID {
		return UserListUser{}, errMissingUserListID
	}
	return user, nil
}
