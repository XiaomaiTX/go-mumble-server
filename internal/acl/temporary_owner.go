package acl

import (
	"strings"

	"github.com/dchote/go-mumble-server/pkg/mumble"
)

// TemporaryOwner is bound to a Core-resolved stable identity, or a guest's
// transport-attested certificate. It is never persisted or exported to peers.
type TemporaryOwner struct {
	UserID      uint32
	External    bool
	Certificate string
}

func (o TemporaryOwner) matches(u *mumble.User) bool {
	if u == nil || o.External != u.ExternalIdentity {
		return false
	}
	if o.UserID != 0 {
		return o.UserID == u.UserID
	}
	return u.UserID == 0 && o.Certificate != "" && strings.EqualFold(o.Certificate, u.CertHash)
}

func (e *Evaluator) SetTemporaryOwner(channelID uint32, owner TemporaryOwner) {
	ch, ok := e.chans.GetChannel(channelID)
	if !ok || !ch.IsTemporary {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.owners == nil {
		e.owners = make(map[uint32]TemporaryOwner)
	}
	e.owners[channelID] = owner
	e.invalidateLocked()
}

func (e *Evaluator) isTemporaryOwner(channelID uint32, u *mumble.User) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	owner, ok := e.owners[channelID]
	return ok && owner.matches(u)
}
