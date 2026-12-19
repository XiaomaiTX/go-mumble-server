package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/dchote/go-mumble-server/internal/acl"
	"github.com/dchote/go-mumble-server/internal/database"
	"github.com/dchote/go-mumble-server/internal/database/models"
	"github.com/dchote/go-mumble-server/internal/httputil"
	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"
)

// ChannelACLService serializes REST changes against the live Core tree and
// native editor. A DB-only router may omit it for offline use.
type ChannelACLService interface {
	ReadChannelACL(context.Context, uint, uint32) (acl.LocalChannelACL, error)
	ReplaceChannelACL(context.Context, uint, uint32, acl.ChannelACLUpdate) error
}

// ACLHandler handles ACL and group REST endpoints.
type ACLHandler struct {
	db          *gorm.DB
	CoreACL     ChannelACLService
	OnACLChange func(serverID uint) // fallback notification if CoreACL is absent
}

// NewACLHandler creates an ACLHandler.
func NewACLHandler(db *gorm.DB, onACLChange func(serverID uint)) *ACLHandler {
	return &ACLHandler{db: db, OnACLChange: onACLChange}
}

// ACLResponse is the GET response for channel ACL.
type ACLResponse struct {
	InheritACLs bool           `json:"inherit_acls"`
	Groups      []ACLGroupResp `json:"groups"`
	ACLs        []ACLEntryResp `json:"acls"`
}

type ACLGroupResp struct {
	ID            uint     `json:"id"`
	Name          string   `json:"name"`
	Inherit       bool     `json:"inherit"`
	Inheritable   bool     `json:"inheritable"`
	AddUserIDs    []uint32 `json:"add_user_ids"`
	RemoveUserIDs []uint32 `json:"remove_user_ids"`
}

type ACLEntryResp struct {
	ID          uint   `json:"id"`
	Priority    int    `json:"priority"`
	ApplyHere   bool   `json:"apply_here"`
	ApplySubs   bool   `json:"apply_subs"`
	UserID      *int32 `json:"user_id,omitempty"`
	GroupName   string `json:"group_name"`
	AccessToken string `json:"access_token"`
	EvalHere    bool   `json:"eval_here"`
	Invert      bool   `json:"invert"`
	Grant       uint32 `json:"grant"`
	Deny        uint32 `json:"deny"`
}

// Get returns ACL and groups for a channel.
func (h *ACLHandler) Get(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	serverID, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid server id"}`, http.StatusBadRequest)
		return
	}
	chIDStr := chi.URLParam(r, "channelId")
	channelID, err := strconv.ParseUint(chIDStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid channel id"}`, http.StatusBadRequest)
		return
	}
	var view acl.LocalChannelACL
	if h.CoreACL != nil {
		view, err = h.CoreACL.ReadChannelACL(r.Context(), uint(serverID), uint32(channelID))
	} else {
		view, err = acl.ReadChannelACL(r.Context(), h.db, uint(serverID), uint32(channelID))
	}
	if err != nil {
		writeChannelACLError(w, err, "failed to load ACL")
		return
	}
	gr := make([]ACLGroupResp, 0, len(view.Groups))
	for _, g := range view.Groups {
		gr = append(gr, ACLGroupResp{
			ID: g.ID, Name: g.Name, Inherit: g.Inherit, Inheritable: g.Inheritable,
			AddUserIDs: g.AddUserIDs, RemoveUserIDs: g.RemoveUserIDs,
		})
	}
	ar := make([]ACLEntryResp, 0, len(view.ACLs))
	for _, a := range view.ACLs {
		ar = append(ar, ACLEntryResp{
			ID: a.ID, Priority: a.Priority, ApplyHere: a.ApplyHere, ApplySubs: a.ApplySubs,
			UserID: a.UserID, GroupName: a.GroupName, AccessToken: a.AccessToken,
			EvalHere: a.EvalHere, Invert: a.Invert, Grant: a.Grant, Deny: a.Deny,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ACLResponse{InheritACLs: view.InheritACLs, Groups: gr, ACLs: ar})
}

// Put replaces ACL and groups for a channel.
func (h *ACLHandler) Put(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	serverID, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid server id"}`, http.StatusBadRequest)
		return
	}
	chIDStr := chi.URLParam(r, "channelId")
	channelID, err := strconv.ParseUint(chIDStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid channel id"}`, http.StatusBadRequest)
		return
	}
	var body struct {
		InheritACLs *bool `json:"inherit_acls"`
		Groups      []struct {
			Name          string   `json:"name"`
			Inherit       bool     `json:"inherit"`
			Inheritable   bool     `json:"inheritable"`
			AddUserIDs    []uint32 `json:"add_user_ids"`
			RemoveUserIDs []uint32 `json:"remove_user_ids"`
		} `json:"groups"`
		ACLs []struct {
			Priority    int    `json:"priority"`
			ApplyHere   bool   `json:"apply_here"`
			ApplySubs   bool   `json:"apply_subs"`
			UserID      *int32 `json:"user_id"`
			GroupName   string `json:"group_name"`
			AccessToken string `json:"access_token"`
			EvalHere    bool   `json:"eval_here"`
			Invert      bool   `json:"invert"`
			Grant       uint32 `json:"grant"`
			Deny        uint32 `json:"deny"`
		} `json:"acls"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}
	update := acl.ChannelACLUpdate{InheritACLs: body.InheritACLs}
	for _, g := range body.Groups {
		update.Groups = append(update.Groups, models.ChannelGroup{Name: g.Name, Inherit: g.Inherit, Inheritable: g.Inheritable,
			AddUserIDs: g.AddUserIDs, RemoveUserIDs: g.RemoveUserIDs})
	}
	for _, a := range body.ACLs {
		update.ACLs = append(update.ACLs, models.ChannelACL{Priority: a.Priority, ApplyHere: a.ApplyHere, ApplySubs: a.ApplySubs,
			UserID: a.UserID, GroupName: a.GroupName, AccessToken: a.AccessToken, EvalHere: a.EvalHere, Invert: a.Invert, Grant: a.Grant, Deny: a.Deny})
	}
	if h.CoreACL != nil {
		err = h.CoreACL.ReplaceChannelACL(r.Context(), uint(serverID), uint32(channelID), update)
	} else {
		err = acl.ReplaceChannelACL(r.Context(), h.db, uint(serverID), uint32(channelID), update, nil)
	}
	if err != nil {
		writeChannelACLError(w, err, "failed to save ACL")
		return
	}
	if h.CoreACL == nil && h.OnACLChange != nil {
		h.OnACLChange(uint(serverID))
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeChannelACLError(w http.ResponseWriter, err error, fallback string) {
	switch {
	case errors.Is(err, acl.ErrChannelNotFound):
		httputil.WriteError(w, http.StatusNotFound, "channel not found", "channel_not_found", nil)
	case errors.Is(err, acl.ErrTemporaryChannelACL):
		httputil.WriteError(w, http.StatusConflict, "temporary channel ACLs are read-only", "temporary_channel_acl_readonly", nil)
	case errors.Is(err, database.ErrRegisteredUserStoreBusy):
		writeRegisteredUserStoreError(w, err, fallback)
	default:
		http.Error(w, `{"error":"`+fallback+`"}`, http.StatusInternalServerError)
	}
}
