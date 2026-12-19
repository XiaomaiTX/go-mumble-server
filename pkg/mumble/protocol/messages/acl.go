package messages

import (
	"fmt"
	"math"

	"github.com/dchote/go-mumble-server/pkg/mumble/protocol/wire"
)

// ACL (type 13). On decode absent inherit_acls is true (proto2 default).
// ChannelID is required and sent even for root. Set HasInheritACLs or HasQuery
// to explicitly write the associated field. For existing producers, false
// InheritACLs and true Query are also written without the has bits.
type ACL struct {
	ChannelID      uint32
	InheritACLs    bool
	HasInheritACLs bool
	Groups         []ACLGroup
	ACLs           []ACLEntry
	Query          bool
	HasQuery       bool
}

// ACLGroup reports effective inheritance separately from local settings.
// Proto2 defaults for all three bools are true; use their has bits to encode
// either value, and distinguish absent inherited (normal for a client edit).
type ACLGroup struct {
	Name             string
	Inherited        bool
	HasInherited     bool
	Inherit          bool
	HasInherit       bool
	Inheritable      bool
	HasInheritable   bool
	Add              []uint32
	Remove           []uint32
	InheritedMembers []uint32
}

// ACLEntry holds one ordered rule. Identity and group presence is independent
// of their defaults, so explicit user_id=0 cannot masquerade as a group rule.
type ACLEntry struct {
	ApplyHere    bool
	HasApplyHere bool
	ApplySubs    bool
	HasApplySubs bool
	Inherited    bool
	HasInherited bool
	UserID       *uint32
	Group        *string
	Grant        uint32
	HasGrant     bool
	Deny         uint32
	HasDeny      bool
}

func aclVarint(b []byte, field int, value uint32) []byte {
	return wire.AppendVarint(wire.AppendTag(b, field, wire.WireVarint), uint64(value))
}

func aclBool(b []byte, field int, value, present bool) []byte {
	if !present {
		return b
	}
	if value {
		return aclVarint(b, field, 1)
	}
	return aclVarint(b, field, 0)
}

func (m *ACL) Marshal() ([]byte, error) {
	b := aclVarint(nil, 1, m.ChannelID)
	b = aclBool(b, 2, m.InheritACLs, m.HasInheritACLs || !m.InheritACLs)
	for _, g := range m.Groups {
		group := wire.AppendString(nil, 1, g.Name)
		group = aclBool(group, 2, g.Inherited, g.HasInherited)
		group = aclBool(group, 3, g.Inherit, g.HasInherit)
		group = aclBool(group, 4, g.Inheritable, g.HasInheritable)
		for _, id := range g.Add {
			group = aclVarint(group, 5, id)
		}
		for _, id := range g.Remove {
			group = aclVarint(group, 6, id)
		}
		for _, id := range g.InheritedMembers {
			group = aclVarint(group, 7, id)
		}
		b = wire.AppendBytes(b, 3, group)
	}
	for _, a := range m.ACLs {
		entry := aclBool(nil, 1, a.ApplyHere, a.HasApplyHere)
		entry = aclBool(entry, 2, a.ApplySubs, a.HasApplySubs)
		entry = aclBool(entry, 3, a.Inherited, a.HasInherited)
		if a.UserID != nil {
			entry = aclVarint(entry, 4, *a.UserID)
		}
		if a.Group != nil {
			entry = wire.AppendString(entry, 5, *a.Group)
		}
		if a.HasGrant || a.Grant != 0 {
			entry = aclVarint(entry, 6, a.Grant)
		}
		if a.HasDeny || a.Deny != 0 {
			entry = aclVarint(entry, 7, a.Deny)
		}
		b = wire.AppendBytes(b, 4, entry)
	}
	return aclBool(b, 5, m.Query, m.HasQuery || m.Query), nil
}

func (m *ACL) Unmarshal(b []byte) error {
	*m = ACL{InheritACLs: true}
	var hasChannelID bool
	err := readACLFields(b, func(field, wt int, b []byte) (int, error) {
		switch field {
		case 1, 2, 5:
			v, n, err := readACLU32(b, wt)
			if err != nil {
				return 0, err
			}
			switch field {
			case 1:
				m.ChannelID, hasChannelID = v, true
			case 2:
				m.InheritACLs, m.HasInheritACLs = v != 0, true
			case 5:
				m.Query, m.HasQuery = v != 0, true
			}
			return n, nil
		case 3, 4:
			payload, n, err := readACLBytes(b, wt)
			if err != nil {
				return 0, err
			}
			if field == 3 {
				g, err := readACLGroup(payload)
				if err != nil {
					return 0, err
				}
				m.Groups = append(m.Groups, g)
			} else {
				a, err := readACLEntry(payload)
				if err != nil {
					return 0, err
				}
				m.ACLs = append(m.ACLs, a)
			}
			return n, nil
		default:
			return wire.SkipField(b, wt)
		}
	})
	if err != nil {
		return err
	}
	if !hasChannelID {
		return fmt.Errorf("ACL: missing channel_id")
	}
	return nil
}

func readACLGroup(b []byte) (ACLGroup, error) {
	g := ACLGroup{Inherited: true, Inherit: true, Inheritable: true}
	var hasName bool
	err := readACLFields(b, func(field, wt int, b []byte) (int, error) {
		switch field {
		case 1:
			v, n, err := readACLBytes(b, wt)
			if err == nil {
				g.Name, hasName = string(v), true
			}
			return n, err
		case 2, 3, 4:
			v, n, err := readACLU32(b, wt)
			if err != nil {
				return 0, err
			}
			switch field {
			case 2:
				g.Inherited, g.HasInherited = v != 0, true
			case 3:
				g.Inherit, g.HasInherit = v != 0, true
			case 4:
				g.Inheritable, g.HasInheritable = v != 0, true
			}
			return n, nil
		case 5:
			return readACLIDs(b, wt, &g.Add)
		case 6:
			return readACLIDs(b, wt, &g.Remove)
		case 7:
			return readACLIDs(b, wt, &g.InheritedMembers)
		default:
			return wire.SkipField(b, wt)
		}
	})
	if err == nil && !hasName {
		err = fmt.Errorf("ACL group: missing name")
	}
	return g, err
}

func readACLEntry(b []byte) (ACLEntry, error) {
	a := ACLEntry{ApplyHere: true, ApplySubs: true, Inherited: true}
	err := readACLFields(b, func(field, wt int, b []byte) (int, error) {
		switch field {
		case 1, 2, 3, 4, 6, 7:
			v, n, err := readACLU32(b, wt)
			if err != nil {
				return 0, err
			}
			switch field {
			case 1:
				a.ApplyHere, a.HasApplyHere = v != 0, true
			case 2:
				a.ApplySubs, a.HasApplySubs = v != 0, true
			case 3:
				a.Inherited, a.HasInherited = v != 0, true
			case 4:
				a.UserID = &v
			case 6:
				a.Grant, a.HasGrant = v, true
			case 7:
				a.Deny, a.HasDeny = v, true
			}
			return n, nil
		case 5:
			v, n, err := readACLBytes(b, wt)
			if err == nil {
				s := string(v)
				a.Group = &s
			}
			return n, err
		default:
			return wire.SkipField(b, wt)
		}
	})
	return a, err
}

func readACLFields(b []byte, decode func(int, int, []byte) (int, error)) error {
	for len(b) != 0 {
		field, wt, n, err := wire.ReadTag(b)
		if err != nil {
			return err
		}
		if field <= 0 || field > (1<<29)-1 || n > 5 {
			return wire.ErrInvalidTag
		}
		b = b[n:]
		n, err = decode(field, wt, b)
		if err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

func readACLBytes(b []byte, wt int) ([]byte, int, error) {
	if wt != wire.WireLengthDelimited {
		return nil, 0, wire.ErrInvalidTag
	}
	l, n, err := readACLU32(b, wire.WireVarint)
	if err != nil {
		return nil, 0, err
	}
	if uint64(len(b)-n) < uint64(l) {
		return nil, 0, wire.ErrBufferTooShort
	}
	end := n + int(l)
	return b[n:end], end, nil
}

func readACLU32(b []byte, wt int) (uint32, int, error) {
	if wt != wire.WireVarint {
		return 0, 0, wire.ErrInvalidTag
	}
	v, n, err := wire.ReadVarint(b)
	if err != nil {
		return 0, 0, err
	}
	if n > 5 || v > math.MaxUint32 {
		return 0, 0, wire.ErrInvalidTag
	}
	return uint32(v), n, nil
}

func readACLIDs(b []byte, wt int, out *[]uint32) (int, error) {
	if wt != wire.WireLengthDelimited {
		v, n, err := readACLU32(b, wt)
		if err == nil {
			*out = append(*out, v)
		}
		return n, err
	}
	values, n, err := readACLBytes(b, wt)
	if err != nil {
		return 0, err
	}
	for len(values) != 0 {
		v, consumed, err := readACLU32(values, wire.WireVarint)
		if err != nil {
			return 0, err
		}
		*out = append(*out, v)
		values = values[consumed:]
	}
	return n, nil
}
