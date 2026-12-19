package messages

import (
	"fmt"

	"github.com/dchote/go-mumble-server/pkg/mumble/protocol/wire"
)

// ChannelRemove (type 6).
type ChannelRemove struct {
	ChannelID uint32
}

func (m *ChannelRemove) Marshal() ([]byte, error) {
	var b []byte
	b = wire.AppendTag(b, 1, wire.WireVarint)
	b = wire.AppendVarint(b, uint64(m.ChannelID))
	return b, nil
}

func (m *ChannelRemove) Unmarshal(data []byte) error {
	b := data
	for len(b) > 0 {
		fn, wt, n, err := wire.ReadTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		switch fn {
		case 1:
			v, n, err := wire.ReadVarint(b)
			if err != nil {
				return err
			}
			b = b[n:]
			m.ChannelID = uint32(v)
		default:
			skip, err := wire.SkipField(b, wt)
			if err != nil {
				return err
			}
			b = b[skip:]
		}
	}
	return nil
}

// ChannelState field-presence bits for optional channel metadata.
const (
	ChannelStateSetName uint32 = 1 << iota
	ChannelStateSetDescription
	ChannelStateSetPosition
	ChannelStateSetMaxUsers
	ChannelStateSetTemporary
)

// ChannelState (type 7).
type ChannelState struct {
	ChannelID          uint32
	Parent             uint32
	HasParent          bool // if true, parent field is sent on wire; root omits parent
	Name               string
	Links              []uint32
	Description        string
	LinksAdd           []uint32
	LinksRemove        []uint32
	Temporary          bool
	Position           int32
	DescriptionHash    []byte
	MaxUsers           uint32
	IsEnterRestricted  bool
	HasEnterRestricted bool // proto2 presence: false must still be sendable after ACL removal
	CanEnter           bool
	HasCanEnter        bool // proto2 presence: can_enter is specific to the receiving user

	// SetFields records decoded metadata presence and lets callers encode explicit defaults.
	// Non-default metadata values are sent even if their bits are not set.
	SetFields uint32
	// OmitChannelID distinguishes an absent channel_id from the root ID (0).
	// The Go zero value still encodes channel_id = 0 for compatibility.
	// Omission is only valid when ChannelID is zero.
	OmitChannelID bool
}

// Has reports whether the given metadata presence bit is set.
func (m *ChannelState) Has(bit uint32) bool { return m.SetFields&bit != 0 }

func (m *ChannelState) Marshal() ([]byte, error) {
	var b []byte
	if !m.OmitChannelID {
		b = wire.AppendTag(b, 1, wire.WireVarint)
		b = wire.AppendVarint(b, uint64(m.ChannelID))
	} else if m.ChannelID != 0 {
		return nil, fmt.Errorf("ChannelState: OmitChannelID conflicts with channel_id = %d", m.ChannelID)
	}
	// Only write parent for non-root; Murmur omits parent for root (proto2 optional)
	if m.HasParent {
		b = wire.AppendTag(b, 2, wire.WireVarint)
		b = wire.AppendVarint(b, uint64(m.Parent))
	}
	if m.Has(ChannelStateSetName) || m.Name != "" {
		b = wire.AppendString(b, 3, m.Name)
	}
	for _, v := range m.Links {
		b = wire.AppendTag(b, 4, wire.WireVarint)
		b = wire.AppendVarint(b, uint64(v))
	}
	if m.Has(ChannelStateSetDescription) || m.Description != "" {
		b = wire.AppendString(b, 5, m.Description)
	}
	for _, v := range m.LinksAdd {
		b = wire.AppendTag(b, 6, wire.WireVarint)
		b = wire.AppendVarint(b, uint64(v))
	}
	for _, v := range m.LinksRemove {
		b = wire.AppendTag(b, 7, wire.WireVarint)
		b = wire.AppendVarint(b, uint64(v))
	}
	if m.Has(ChannelStateSetTemporary) || m.Temporary {
		b = wire.AppendTag(b, 8, wire.WireVarint)
		if m.Temporary {
			b = wire.AppendVarint(b, 1)
		} else {
			b = wire.AppendVarint(b, 0)
		}
	}
	if m.Has(ChannelStateSetPosition) || m.Position != 0 {
		b = wire.AppendTag(b, 9, wire.WireVarint)
		b = wire.AppendVarint(b, uint64(m.Position))
	}
	if len(m.DescriptionHash) > 0 {
		b = wire.AppendBytes(b, 10, m.DescriptionHash)
	}
	if m.Has(ChannelStateSetMaxUsers) || m.MaxUsers != 0 {
		b = wire.AppendTag(b, 11, wire.WireVarint)
		b = wire.AppendVarint(b, uint64(m.MaxUsers))
	}
	if m.HasEnterRestricted || m.IsEnterRestricted {
		b = wire.AppendTag(b, 12, wire.WireVarint)
		if m.IsEnterRestricted {
			b = wire.AppendVarint(b, 1)
		} else {
			b = wire.AppendVarint(b, 0)
		}
	}
	if m.HasCanEnter || m.CanEnter {
		b = wire.AppendTag(b, 13, wire.WireVarint)
		if m.CanEnter {
			b = wire.AppendVarint(b, 1)
		} else {
			b = wire.AppendVarint(b, 0)
		}
	}
	return b, nil
}

func (m *ChannelState) Unmarshal(data []byte) error {
	// Presence describes this payload, not fields left from a previous decode.
	*m = ChannelState{OmitChannelID: true}
	b := data
	for len(b) > 0 {
		fn, wt, n, err := wire.ReadTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		switch fn {
		case 1, 2, 4, 6, 7, 8, 9, 11, 12, 13:
			if wt != wire.WireVarint {
				return fmt.Errorf("ChannelState: field %d has wire type %d, want %d", fn, wt, wire.WireVarint)
			}
			v, n, err := wire.ReadVarint(b)
			if err != nil {
				return err
			}
			b = b[n:]
			switch fn {
			case 1:
				m.ChannelID = uint32(v)
				m.OmitChannelID = false
			case 2:
				m.Parent = uint32(v)
				m.HasParent = true
			case 4:
				m.Links = append(m.Links, uint32(v))
			case 6:
				m.LinksAdd = append(m.LinksAdd, uint32(v))
			case 7:
				m.LinksRemove = append(m.LinksRemove, uint32(v))
			case 8:
				m.Temporary = v != 0
				m.SetFields |= ChannelStateSetTemporary
			case 9:
				m.Position = int32(v)
				m.SetFields |= ChannelStateSetPosition
			case 11:
				m.MaxUsers = uint32(v)
				m.SetFields |= ChannelStateSetMaxUsers
			case 12:
				m.IsEnterRestricted = v != 0
				m.HasEnterRestricted = true
			case 13:
				m.CanEnter = v != 0
				m.HasCanEnter = true
			}
		case 3, 5, 10:
			if wt != wire.WireLengthDelimited {
				return fmt.Errorf("ChannelState: field %d has wire type %d, want %d", fn, wt, wire.WireLengthDelimited)
			}
			v, n, err := wire.ReadLengthDelimited(b)
			if err != nil {
				return err
			}
			b = b[n:]
			switch fn {
			case 3:
				m.Name = string(v)
				m.SetFields |= ChannelStateSetName
			case 5:
				m.Description = string(v)
				m.SetFields |= ChannelStateSetDescription
			case 10:
				m.DescriptionHash = v
			}
		default:
			skip, err := wire.SkipField(b, wt)
			if err != nil {
				return err
			}
			b = b[skip:]
		}
	}
	return nil
}
