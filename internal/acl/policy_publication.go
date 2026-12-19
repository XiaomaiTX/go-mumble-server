package acl

import (
	"github.com/dchote/go-mumble-server/pkg/mumble"
	"gorm.io/gorm"
)

// PublishChannelPolicy hides the interval between SQLite commit and publishing
// the new inheritance flag in the channel tree. apply must not invoke ordinary
// permission queries or send notifications; refresh clients after this returns.
func (e *Evaluator) PublishChannelPolicy(apply func() error) error {
	e.policyMu.Lock()
	defer e.policyMu.Unlock()
	if err := apply(); err != nil {
		return err
	}
	e.InvalidateCache()
	return nil
}

type candidateInheritance struct {
	channelID uint32
	value     bool
}

// CandidateAllowsWrite tests the same policy evaluator against the uncommitted
// ACL and group rows. Call it only inside the durable writer's validation hook,
// under PublishChannelPolicy. No uncommitted result enters the permission cache.
func (e *Evaluator) CandidateAllowsWrite(tx *gorm.DB, subject Subject, changedID uint32, inherit *bool) (bool, error) {
	u, err := e.resolveUser(subject)
	if err != nil {
		return false, err
	}
	if u != nil && u.IsSuperUser {
		return true, nil
	}
	var candidate *candidateInheritance
	if inherit != nil {
		candidate = &candidateInheritance{channelID: changedID, value: *inherit}
	}
	perms, err := e.evaluate(tx, subject, changedID, u, candidate)
	if err != nil || mumble.Permission(perms)&mumble.PermissionWrite != 0 {
		return err == nil, err
	}
	root := e.chans.RootID()
	if changedID == root {
		return false, nil
	}
	perms, err = e.evaluate(tx, subject, root, u, candidate)
	return err == nil && mumble.Permission(perms)&mumble.PermissionWrite != 0, err
}
