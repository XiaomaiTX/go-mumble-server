package messages

import "github.com/dchote/go-mumble-server/pkg/mumble/protocol/wire"

// Ping (type 3).
type Ping struct {
	Timestamp  uint64
	Good       uint32
	Late       uint32
	Lost       uint32
	Resync     uint32
	UDPPackets uint32
	TCPPackets uint32
	UDPPingAvg float32
	UDPPingVar float32
	TCPPingAvg float32
	TCPPingVar float32
	SetFields  PingFields
}

type PingFields uint16

const (
	PingSetTimestamp PingFields = 1 << iota
	PingSetGood
	PingSetLate
	PingSetLost
	PingSetResync
	PingSetUDPPackets
	PingSetTCPPackets
	PingSetUDPPingAvg
	PingSetUDPPingVar
	PingSetTCPPingAvg
	PingSetTCPPingVar
)

func (m *Ping) Has(field PingFields) bool { return m.SetFields&field != 0 }

func (m *Ping) Marshal() ([]byte, error) {
	var b []byte
	if m.Timestamp != 0 || m.Has(PingSetTimestamp) {
		b = appendStatsVarint(b, 1, m.Timestamp)
	}
	for i, v := range [...]uint32{m.Good, m.Late, m.Lost, m.Resync, m.UDPPackets, m.TCPPackets} {
		if v != 0 || m.Has(1<<(i+1)) {
			b = appendStatsVarint(b, i+2, uint64(v))
		}
	}
	for i, v := range [...]float32{m.UDPPingAvg, m.UDPPingVar, m.TCPPingAvg, m.TCPPingVar} {
		if v != 0 || m.Has(1<<(i+7)) {
			b = wire.AppendFixed32(wire.AppendTag(b, i+8, wire.WireFixed32), wire.Float32bits(v))
		}
	}
	return b, nil
}

func (m *Ping) Unmarshal(b []byte) error {
	uints := [6]*uint32{&m.Good, &m.Late, &m.Lost, &m.Resync, &m.UDPPackets, &m.TCPPackets}
	floats := [4]*float32{&m.UDPPingAvg, &m.UDPPingVar, &m.TCPPingAvg, &m.TCPPingVar}
	for len(b) > 0 {
		fn, wt, n, err := wire.ReadTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		switch {
		case fn == 1:
			if wt != wire.WireVarint {
				return wire.ErrInvalidTag
			}
			v, n, err := wire.ReadVarint(b)
			if err != nil {
				return err
			}
			if n == 10 && b[9] > 1 {
				return wire.ErrInvalidTag
			}
			m.Timestamp, b = v, b[n:]
		case fn >= 2 && fn <= 7:
			v, n, err := readStatsUint32(b, wt)
			if err != nil {
				return err
			}
			*uints[fn-2], b = v, b[n:]
		case fn >= 8 && fn <= 11:
			if wt != wire.WireFixed32 {
				return wire.ErrInvalidTag
			}
			if len(b) < 4 {
				return wire.ErrBufferTooShort
			}
			*floats[fn-8], b = wire.Float32frombits(wire.ReadFixed32(b)), b[4:]
		default:
			n, err := wire.SkipField(b, wt)
			if err != nil {
				return err
			}
			b = b[n:]
			continue
		}
		m.SetFields |= 1 << (fn - 1)
	}
	return nil
}
