package messages

import "github.com/dchote/go-mumble-server/pkg/mumble/protocol/wire"

// UserStats (type 22) implements the non-DER fields of Mumble 1.5.915.
// Certificate chains and newer rolling_stats are deliberately not modeled.
type UserStats struct {
	Session           uint32
	StatsOnly         bool
	FromClient        *UserStatsCounters
	FromServer        *UserStatsCounters
	UDPPackets        uint32
	TCPPackets        uint32
	UDPPingAvg        float32
	UDPPingVar        float32
	TCPPingAvg        float32
	TCPPingVar        float32
	Version           *Version
	CeltVersions      []int32
	Address           []byte
	Bandwidth         uint32
	OnlineSecs        uint32
	IdleSecs          uint32
	StrongCertificate bool
	Opus              bool
	SetFields         UserStatsFields
}

type UserStatsFields uint32

// Field masks use the corresponding proto tag minus one.
const (
	UserStatsSetSession           UserStatsFields = 1 << (1 - 1)
	UserStatsSetStatsOnly         UserStatsFields = 1 << (2 - 1)
	UserStatsSetUDPPackets        UserStatsFields = 1 << (6 - 1)
	UserStatsSetTCPPackets        UserStatsFields = 1 << (7 - 1)
	UserStatsSetUDPPingAvg        UserStatsFields = 1 << (8 - 1)
	UserStatsSetUDPPingVar        UserStatsFields = 1 << (9 - 1)
	UserStatsSetTCPPingAvg        UserStatsFields = 1 << (10 - 1)
	UserStatsSetTCPPingVar        UserStatsFields = 1 << (11 - 1)
	UserStatsSetBandwidth         UserStatsFields = 1 << (15 - 1)
	UserStatsSetOnlineSecs        UserStatsFields = 1 << (16 - 1)
	UserStatsSetIdleSecs          UserStatsFields = 1 << (17 - 1)
	UserStatsSetStrongCertificate UserStatsFields = 1 << (18 - 1)
	UserStatsSetOpus              UserStatsFields = 1 << (19 - 1)
)

func (m *UserStats) Has(field UserStatsFields) bool { return m.SetFields&field != 0 }

// UserStatsCounters is the optional nested UserStats.Stats message.
type UserStatsCounters struct {
	Good, Late, Lost, Resync uint32
	SetFields                UserStatsCounterFields
}

type UserStatsCounterFields uint8

const (
	UserStatsCounterGood UserStatsCounterFields = 1 << iota
	UserStatsCounterLate
	UserStatsCounterLost
	UserStatsCounterResync
	UserStatsCounterAll = UserStatsCounterGood | UserStatsCounterLate | UserStatsCounterLost | UserStatsCounterResync
)

func (m *UserStatsCounters) counters() [4]*uint32 {
	return [4]*uint32{&m.Good, &m.Late, &m.Lost, &m.Resync}
}

func (m *UserStatsCounters) marshal() []byte {
	var b []byte
	for i, v := range m.counters() {
		if *v != 0 || m.SetFields&(1<<i) != 0 {
			b = appendStatsVarint(b, i+1, uint64(*v))
		}
	}
	return b
}

func (m *UserStatsCounters) unmarshal(b []byte) error {
	fields := m.counters()
	for len(b) > 0 {
		fn, wt, n, err := wire.ReadTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		if fn >= 1 && fn <= len(fields) {
			v, n, err := readStatsUint32(b, wt)
			if err != nil {
				return err
			}
			*fields[fn-1] = v
			m.SetFields |= 1 << (fn - 1)
			b = b[n:]
		} else {
			n, err := wire.SkipField(b, wt)
			if err != nil {
				return err
			}
			b = b[n:]
		}
	}
	return nil
}

func appendStatsVarint(b []byte, field int, value uint64) []byte {
	return wire.AppendVarint(wire.AppendTag(b, field, wire.WireVarint), value)
}

func readStatsUint32(b []byte, wt int) (uint32, int, error) {
	if wt != wire.WireVarint {
		return 0, 0, wire.ErrInvalidTag
	}
	v, n, err := wire.ReadVarint(b)
	if err != nil {
		return 0, 0, err
	}
	if v > uint64(^uint32(0)) || (n == 10 && b[9] > 1) {
		return 0, 0, wire.ErrInvalidTag
	}
	return uint32(v), n, nil
}

func statsBool(v bool) uint64 {
	if v {
		return 1
	}
	return 0
}

func (m *UserStats) Marshal() ([]byte, error) {
	var b []byte
	if m.Session != 0 || m.Has(UserStatsSetSession) {
		b = appendStatsVarint(b, 1, uint64(m.Session))
	}
	if m.StatsOnly || m.Has(UserStatsSetStatsOnly) {
		b = appendStatsVarint(b, 2, statsBool(m.StatsOnly))
	}
	if m.FromClient != nil {
		b = wire.AppendBytes(b, 4, m.FromClient.marshal())
	}
	if m.FromServer != nil {
		b = wire.AppendBytes(b, 5, m.FromServer.marshal())
	}
	for i, v := range [...]uint32{m.UDPPackets, m.TCPPackets} {
		fn := 6 + i
		if v != 0 || m.Has(1<<(fn-1)) {
			b = appendStatsVarint(b, fn, uint64(v))
		}
	}
	for i, v := range [...]float32{m.UDPPingAvg, m.UDPPingVar, m.TCPPingAvg, m.TCPPingVar} {
		fn := 8 + i
		if v != 0 || m.Has(1<<(fn-1)) {
			b = wire.AppendFixed32(wire.AppendTag(b, fn, wire.WireFixed32), wire.Float32bits(v))
		}
	}
	if m.Version != nil {
		v, err := m.Version.Marshal()
		if err != nil {
			return nil, err
		}
		b = wire.AppendBytes(b, 12, v)
	}
	for _, v := range m.CeltVersions {
		b = appendStatsVarint(b, 13, uint64(v))
	}
	if m.Address != nil {
		b = wire.AppendBytes(b, 14, m.Address)
	}
	for i, v := range [...]uint32{m.Bandwidth, m.OnlineSecs, m.IdleSecs} {
		fn := 15 + i
		if v != 0 || m.Has(1<<(fn-1)) {
			b = appendStatsVarint(b, fn, uint64(v))
		}
	}
	if m.StrongCertificate || m.Has(UserStatsSetStrongCertificate) {
		b = appendStatsVarint(b, 18, statsBool(m.StrongCertificate))
	}
	if m.Opus || m.Has(UserStatsSetOpus) {
		b = appendStatsVarint(b, 19, statsBool(m.Opus))
	}
	return b, nil
}

func (m *UserStats) Unmarshal(b []byte) error {
	for len(b) > 0 {
		fn, wt, n, err := wire.ReadTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		switch fn {
		case 1, 2, 6, 7, 15, 16, 17, 18, 19:
			v, n, err := readStatsUint32(b, wt)
			if err != nil {
				return err
			}
			b = b[n:]
			m.SetFields |= 1 << (fn - 1)
			switch fn {
			case 1:
				m.Session = v
			case 2:
				m.StatsOnly = v != 0
			case 6:
				m.UDPPackets = v
			case 7:
				m.TCPPackets = v
			case 15:
				m.Bandwidth = v
			case 16:
				m.OnlineSecs = v
			case 17:
				m.IdleSecs = v
			case 18:
				m.StrongCertificate = v != 0
			case 19:
				m.Opus = v != 0
			}
		case 8, 9, 10, 11:
			if wt != wire.WireFixed32 {
				return wire.ErrInvalidTag
			}
			if len(b) < 4 {
				return wire.ErrBufferTooShort
			}
			fields := [4]*float32{&m.UDPPingAvg, &m.UDPPingVar, &m.TCPPingAvg, &m.TCPPingVar}
			*fields[fn-8] = wire.Float32frombits(wire.ReadFixed32(b))
			b = b[4:]
			m.SetFields |= 1 << (fn - 1)
		case 4, 5, 12, 14:
			if wt != wire.WireLengthDelimited {
				return wire.ErrInvalidTag
			}
			part, n, err := wire.ReadLengthDelimited(b)
			if err != nil {
				return err
			}
			b = b[n:]
			switch fn {
			case 4, 5:
				field := &m.FromClient
				if fn == 5 {
					field = &m.FromServer
				}
				if *field == nil {
					*field = &UserStatsCounters{}
				}
				if err := (*field).unmarshal(part); err != nil {
					return err
				}
			case 12:
				if m.Version == nil {
					m.Version = &Version{}
				}
				if err := m.Version.Unmarshal(part); err != nil {
					return err
				}
			case 14:
				m.Address = append([]byte{}, part...)
			}
		case 13:
			switch wt {
			case wire.WireVarint:
				v, n, err := wire.ReadVarint(b)
				if err != nil {
					return err
				}
				m.CeltVersions = append(m.CeltVersions, int32(v))
				b = b[n:]
			case wire.WireLengthDelimited:
				part, n, err := wire.ReadLengthDelimited(b)
				if err != nil {
					return err
				}
				b = b[n:]
				for len(part) > 0 {
					v, n, err := wire.ReadVarint(part)
					if err != nil {
						return err
					}
					m.CeltVersions = append(m.CeltVersions, int32(v))
					part = part[n:]
				}
			default:
				return wire.ErrInvalidTag
			}
		default:
			n, err := wire.SkipField(b, wt)
			if err != nil {
				return err
			}
			b = b[n:]
		}
	}
	return nil
}
