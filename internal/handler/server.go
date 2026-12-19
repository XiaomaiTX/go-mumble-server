package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/dchote/go-mumble-server/internal/acl"
	"github.com/dchote/go-mumble-server/internal/auth"
	"github.com/dchote/go-mumble-server/internal/channel"
	"github.com/dchote/go-mumble-server/internal/config"
	"github.com/dchote/go-mumble-server/internal/database"
	"github.com/dchote/go-mumble-server/internal/database/models"
	"github.com/dchote/go-mumble-server/internal/httputil"
	"github.com/dchote/go-mumble-server/pkg/mumble"
	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"
)

// OnChannelMutated is called when channels are created, updated, or deleted via REST.
// ch is the channel for create/update; for delete, ch is nil and channelID is the removed ID.
type OnChannelMutated func(serverID uint, ch interface{}, channelID uint32, removed bool)

// OnConfigChange is called when per-server config is updated via REST (e.g. voice_debug).
type OnConfigChange func(serverID uint)

// ConnectedUserLister lists connected Mumble users; used by GetUsers.
type ConnectedUserLister interface {
	ListConnected(serverID uint, db *gorm.DB, includeSensitive bool) interface{}
}

// ConnectedUserActioner performs kick, mute, ban on connected users (REST-initiated).
type ConnectedUserActioner interface {
	Kick(serverID uint, sessionID uint32, reason string) (ok bool)
	Mute(serverID uint, sessionID uint32, mute bool) (ok bool)
	BanAndKick(serverID uint, sessionID uint32, reason string) (ok bool)
}

// ChannelCryptoLister returns per-channel crypto mode strings for a virtual server.
type ChannelCryptoLister interface {
	ChannelCryptoModes(serverID uint) map[uint32]string
}

// ChannelController is the live Core's serialized management surface.
type ChannelController interface {
	ListChannels() []*mumble.Channel
	CreatePermanentChannel(parent uint32, name, description string, position int32, maxUsers uint32) (*mumble.Channel, error)
	UpdateManagedChannel(id uint32, opts channel.UpdateOpts) error
	DeleteManagedChannel(id uint32) error
}

// ServerHandler handles server and channel REST endpoints.
type ServerHandler struct {
	Channels         ChannelController
	db               *gorm.DB
	connectedUsers   ConnectedUserLister
	userActioner     ConnectedUserActioner
	channelCrypto    ChannelCryptoLister
	getChanMgr       func(serverID uint) *channel.Manager
	onChannelMutated OnChannelMutated
	onConfigChange   OnConfigChange
	metaMumblePort   int
}

// NewServerHandler creates a ServerHandler.
func NewServerHandler(db *gorm.DB, connectedUsers ConnectedUserLister, userActioner ConnectedUserActioner, channelCrypto ChannelCryptoLister, getChanMgr func(serverID uint) *channel.Manager, onChannelMutated OnChannelMutated, onConfigChange OnConfigChange) *ServerHandler {
	meta, _ := config.LoadMetaConfig(db)
	port := 64738
	if meta != nil {
		port = meta.MumblePort
	}
	return &ServerHandler{db: db, connectedUsers: connectedUsers, userActioner: userActioner, channelCrypto: channelCrypto, getChanMgr: getChanMgr, onChannelMutated: onChannelMutated, onConfigChange: onConfigChange, metaMumblePort: port}
}

// List returns the active logical server in the existing collection shape.
func (h *ServerHandler) List(w http.ResponseWriter, r *http.Request) {
	servers := make([]models.VirtualServer, 0, 1)
	if err := h.db.Where("id = ?", database.DefaultVirtualServerID).Find(&servers).Error; err != nil {
		http.Error(w, `{"error":"failed to list servers"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(servers)
}

// Get returns a single virtual server by ID.
func (h *ServerHandler) Get(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid server id"}`, http.StatusBadRequest)
		return
	}
	var vs models.VirtualServer
	if err := h.db.First(&vs, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			httputil.WriteError(w, http.StatusNotFound, "Server not found", "server_not_found", nil)
			return
		}
		http.Error(w, `{"error":"failed to get server"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(vs)
}

// Create preserves the old route without creating non-running instances.
func (h *ServerHandler) Create(w http.ResponseWriter, _ *http.Request) {
	httputil.WriteError(w, http.StatusConflict, "Only the default server is supported", "server_creation_disabled", nil)
}

// Update updates a virtual server.
func (h *ServerHandler) Update(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid server id"}`, http.StatusBadRequest)
		return
	}
	var body struct {
		Name        *string `json:"name"`
		Host        *string `json:"host"`
		Port        *int    `json:"port"`
		MaxUsers    *int    `json:"max_users"`
		WelcomeText *string `json:"welcome_text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}
	var vs models.VirtualServer
	if err := h.db.First(&vs, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			httputil.WriteError(w, http.StatusNotFound, "Server not found", "server_not_found", nil)
			return
		}
		http.Error(w, `{"error":"failed to get server"}`, http.StatusInternalServerError)
		return
	}
	updates := map[string]interface{}{}
	if body.Name != nil {
		vs.Name = *body.Name
		updates["name"] = *body.Name
	}
	if body.Host != nil {
		vs.Host = *body.Host
		updates["host"] = *body.Host
	}
	if body.Port != nil {
		vs.Port = *body.Port
		updates["port"] = *body.Port
	}
	if body.MaxUsers != nil {
		vs.MaxUsers = *body.MaxUsers
		updates["max_users"] = *body.MaxUsers
	}
	if body.WelcomeText != nil {
		vs.WelcomeText = *body.WelcomeText
		updates["welcome_text"] = *body.WelcomeText
	}
	if len(updates) > 0 {
		if err := h.db.Model(&vs).Updates(updates).Error; err != nil {
			http.Error(w, `{"error":"failed to update server"}`, http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(vs)
}

// GetConfig returns per-server config.
func (h *ServerHandler) GetConfig(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid server id"}`, http.StatusBadRequest)
		return
	}
	sc, err := config.LoadServerConfig(h.db, uint(id))
	if err != nil {
		http.Error(w, `{"error":"failed to load config"}`, http.StatusInternalServerError)
		return
	}
	if sc == nil {
		sc = config.DefaultServerConfig()
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"max_users":                sc.MaxUsers,
		"max_bandwidth":            sc.MaxBandwidth,
		"welcome_text":             sc.WelcomeText,
		"default_channel":          sc.DefaultChannel,
		"cert_required":            sc.CertRequired,
		"channel_nesting_limit":    sc.ChannelNestingLimit,
		"channel_count_limit":      sc.ChannelCountLimit,
		"voice_debug":              sc.VoiceDebug,
		"allow_recording":          sc.AllowRecording,
		"max_text_message_length":  sc.MaxTextMessageLength,
		"max_image_message_length": sc.MaxImageMessageLength,
	})
}

// UpdateConfig updates per-server config.
func (h *ServerHandler) UpdateConfig(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid server id"}`, http.StatusBadRequest)
		return
	}
	var body struct {
		MaxUsers              *int    `json:"max_users"`
		MaxBandwidth          *int    `json:"max_bandwidth"`
		WelcomeText           *string `json:"welcome_text"`
		DefaultChannel        *int    `json:"default_channel"`
		CertRequired          *bool   `json:"cert_required"`
		ChannelNestingLimit   *int    `json:"channel_nesting_limit"`
		ChannelCountLimit     *int    `json:"channel_count_limit"`
		VoiceDebug            *bool   `json:"voice_debug"`
		AllowRecording        *bool   `json:"allow_recording"`
		MaxTextMessageLength  *int    `json:"max_text_message_length"`
		MaxImageMessageLength *int    `json:"max_image_message_length"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}
	var sc models.ServerConfig
	if err := h.db.Where("server_id = ?", id).First(&sc).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			sc = models.ServerConfig{ServerID: uint(id)}
			if err := h.db.Create(&sc).Error; err != nil {
				http.Error(w, `{"error":"failed to create config"}`, http.StatusInternalServerError)
				return
			}
		} else {
			http.Error(w, `{"error":"failed to load config"}`, http.StatusInternalServerError)
			return
		}
	}
	updates := map[string]interface{}{}
	if body.MaxUsers != nil {
		updates["max_users"] = *body.MaxUsers
	}
	if body.MaxBandwidth != nil {
		updates["max_bandwidth"] = *body.MaxBandwidth
	}
	if body.WelcomeText != nil {
		updates["welcome_text"] = *body.WelcomeText
	}
	if body.DefaultChannel != nil {
		updates["default_channel"] = *body.DefaultChannel
	}
	if body.CertRequired != nil {
		updates["cert_required"] = *body.CertRequired
	}
	if body.ChannelNestingLimit != nil {
		updates["channel_nesting_limit"] = *body.ChannelNestingLimit
	}
	if body.ChannelCountLimit != nil {
		updates["channel_count_limit"] = *body.ChannelCountLimit
	}
	if body.VoiceDebug != nil {
		updates["voice_debug"] = *body.VoiceDebug
	}
	if body.AllowRecording != nil {
		updates["allow_recording"] = *body.AllowRecording
	}
	if body.MaxTextMessageLength != nil {
		updates["max_text_message_length"] = *body.MaxTextMessageLength
	}
	if body.MaxImageMessageLength != nil {
		updates["max_image_message_length"] = *body.MaxImageMessageLength
	}
	if len(updates) > 0 {
		if err := h.db.Model(&sc).Updates(updates).Error; err != nil {
			http.Error(w, `{"error":"failed to update config"}`, http.StatusInternalServerError)
			return
		}
		if h.onConfigChange != nil {
			h.onConfigChange(uint(id))
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// GetMetaConfig returns global (meta) config.
func (h *ServerHandler) GetMetaConfig(w http.ResponseWriter, r *http.Request) {
	meta, err := config.LoadMetaConfig(h.db)
	if err != nil {
		http.Error(w, `{"error":"failed to load config"}`, http.StatusInternalServerError)
		return
	}
	if meta == nil {
		meta = &config.MetaConfig{
			Host:          "0.0.0.0",
			MumblePort:    64738,
			RESTPort:      64730,
			JWTIssuer:     "go-mumble-server",
			JWTAudience:   "go-mumble-server-api",
			JWTExpiryDays: 30,
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"host":        meta.Host,
		"mumble_port": meta.MumblePort, "rest_port": meta.RESTPort,
		"bonjour": meta.Bonjour, "register_name": meta.RegisterName,
	})
}

// UpdateMetaConfig updates global (meta) config.
func (h *ServerHandler) UpdateMetaConfig(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Host         *string `json:"host"`
		MumblePort   *int    `json:"mumble_port"`
		RESTPort     *int    `json:"rest_port"`
		Bonjour      *bool   `json:"bonjour"`
		RegisterName *string `json:"register_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}
	meta, err := config.LoadMetaConfig(h.db)
	if err != nil || meta == nil {
		meta = &config.MetaConfig{
			Host:       "0.0.0.0",
			MumblePort: 64738, RESTPort: 64730,
			JWTIssuer: "go-mumble-server", JWTAudience: "go-mumble-server-api", JWTExpiryDays: 30,
		}
	}
	if body.Host != nil {
		meta.Host = *body.Host
	}
	if body.MumblePort != nil {
		meta.MumblePort = *body.MumblePort
	}
	if body.RESTPort != nil {
		meta.RESTPort = *body.RESTPort
	}
	if body.Bonjour != nil {
		meta.Bonjour = *body.Bonjour
	}
	if body.RegisterName != nil {
		meta.RegisterName = *body.RegisterName
	}
	if err := config.UpdateMetaConfig(h.db, meta); err != nil {
		http.Error(w, `{"error":"failed to update config"}`, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Delete preserves the old route without deleting the running instance.
func (h *ServerHandler) Delete(w http.ResponseWriter, _ *http.Request) {
	httputil.WriteError(w, http.StatusConflict, "The default server cannot be deleted", "default_server_protected", nil)
}

// GetChannels returns the channel tree for a server. Seeds root channel if none exist.
func (h *ServerHandler) GetChannels(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid server id"}`, http.StatusBadRequest)
		return
	}
	var channels []models.Channel
	if h.Channels != nil {
		for _, ch := range h.Channels.ListChannels() {
			var parent *uint
			if ch.ID != 0 {
				parent = ptr(uint(ch.ParentID))
			}
			channels = append(channels, models.Channel{ID: uint(ch.ID), ServerID: uint(id), ParentID: parent, Name: ch.Name, Description: ch.Description, Position: ch.Position, MaxUsers: ch.MaxUsers, IsTemporary: ch.IsTemporary, Links: ch.Links})
		}
	} else {
		if err := h.db.Where("server_id = ?", id).Order("position, id").Find(&channels).Error; err != nil {
			http.Error(w, `{"error":"failed to list channels"}`, http.StatusInternalServerError)
			return
		}
		if len(channels) == 0 {
			h.chanManager(uint(id))
			if err := h.db.Where("server_id = ?", id).Order("position, id").Find(&channels).Error; err != nil {
				http.Error(w, `{"error":"failed to list channels"}`, http.StatusInternalServerError)
				return
			}
		}
	}
	var cryptoModes map[uint32]string
	if h.channelCrypto != nil {
		cryptoModes = h.channelCrypto.ChannelCryptoModes(uint(id))
	}
	if cryptoModes == nil {
		cryptoModes = make(map[uint32]string)
	}
	tree := buildChannelTree(channels, nil, cryptoModes)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(tree)
}

func (h *ServerHandler) chanManager(serverID uint) *channel.Manager {
	if h.getChanMgr != nil {
		return h.getChanMgr(serverID)
	}
	mgr := channel.NewManager(h.db, serverID)
	_ = acl.EnsureDefaultRootACLs(h.db, serverID)
	return mgr
}

// CreateChannel creates a channel under a parent.
func (h *ServerHandler) CreateChannel(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid server id"}`, http.StatusBadRequest)
		return
	}
	var body struct {
		ParentID    uint32 `json:"parent_id"`
		Name        string `json:"name"`
		Description string `json:"description"`
		Position    int32  `json:"position"`
		Temporary   bool   `json:"is_temporary"`
		MaxUsers    uint32 `json:"max_users"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}
	if body.Name == "" {
		http.Error(w, `{"error":"name is required"}`, http.StatusBadRequest)
		return
	}
	if body.Temporary {
		httputil.WriteError(w, http.StatusConflict, "Create temporary channels from a Mumble client", "temporary_channel_native_only", nil)
		return
	}
	var ch *mumble.Channel
	if h.Channels != nil {
		ch, err = h.Channels.CreatePermanentChannel(body.ParentID, body.Name, body.Description, body.Position, body.MaxUsers)
	} else if mgr := h.chanManager(uint(id)); mgr != nil {
		ch = mgr.Create(body.ParentID, body.Name, body.Description, body.Position, false, body.MaxUsers)
	}
	if err != nil || ch == nil {
		http.Error(w, `{"error":"failed to create channel"}`, http.StatusBadRequest)
		return
	}
	if h.Channels == nil && h.onChannelMutated != nil {
		h.onChannelMutated(uint(id), ch, ch.ID, false)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"id": ch.ID, "parent_id": ch.ParentID, "name": ch.Name, "description": ch.Description,
		"position": ch.Position, "max_users": ch.MaxUsers, "is_temporary": ch.IsTemporary,
	})
}

// UpdateChannel updates a channel.
func (h *ServerHandler) UpdateChannel(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	serverID, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid server id"}`, http.StatusBadRequest)
		return
	}
	chIDStr := chi.URLParam(r, "channelId")
	chID, err := strconv.ParseUint(chIDStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid channel id"}`, http.StatusBadRequest)
		return
	}
	var body struct {
		Name        *string   `json:"name"`
		Description *string   `json:"description"`
		Position    *int32    `json:"position"`
		MaxUsers    *uint32   `json:"max_users"`
		Temporary   *bool     `json:"is_temporary"`
		Links       *[]uint32 `json:"links"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}
	opts := channel.UpdateOpts{Name: body.Name, Description: body.Description, Position: body.Position, MaxUsers: body.MaxUsers}
	if body.Links != nil {
		opts.Links = append([]uint32{}, (*body.Links)...)
	}
	var existing *mumble.Channel
	var mgr *channel.Manager
	if h.Channels != nil {
		for _, ch := range h.Channels.ListChannels() {
			if ch.ID == uint32(chID) {
				existing = ch
				break
			}
		}
	} else if mgr = h.chanManager(uint(serverID)); mgr != nil {
		existing, _ = mgr.GetChannel(uint32(chID))
	}
	if existing == nil {
		http.Error(w, `{"error":"channel not found"}`, http.StatusNotFound)
		return
	}
	if body.Temporary != nil && *body.Temporary != existing.IsTemporary {
		httputil.WriteError(w, http.StatusConflict, "Channel type cannot be changed", "channel_type_immutable", nil)
		return
	}
	if h.Channels != nil {
		if err := h.Channels.UpdateManagedChannel(uint32(chID), opts); err != nil {
			http.Error(w, `{"error":"channel update rejected"}`, http.StatusBadRequest)
			return
		}
	} else {
		changed, ok := mgr.Apply(uint32(chID), opts)
		if !ok {
			http.Error(w, `{"error":"channel update rejected"}`, http.StatusBadRequest)
			return
		}
		if h.onChannelMutated != nil {
			h.onChannelMutated(uint(serverID), existing, uint32(chID), false)
			for _, id := range changed {
				if ch, found := mgr.GetChannel(id); found {
					h.onChannelMutated(uint(serverID), ch, id, false)
				}
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// DeleteChannel removes a channel.
func (h *ServerHandler) DeleteChannel(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	serverID, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid server id"}`, http.StatusBadRequest)
		return
	}
	chIDStr := chi.URLParam(r, "channelId")
	chID, err := strconv.ParseUint(chIDStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid channel id"}`, http.StatusBadRequest)
		return
	}
	removed := false
	if h.Channels != nil {
		removed = h.Channels.DeleteManagedChannel(uint32(chID)) == nil
	} else if mgr := h.chanManager(uint(serverID)); mgr != nil {
		removed = mgr.Remove(uint32(chID))
	}
	if !removed {
		http.Error(w, `{"error":"channel not found, is root, or has children"}`, http.StatusBadRequest)
		return
	}
	if h.Channels == nil && h.onChannelMutated != nil {
		h.onChannelMutated(uint(serverID), nil, uint32(chID), true)
	}
	w.WriteHeader(http.StatusNoContent)
}

// ChannelNode is a channel with nested children for tree display.
type ChannelNode struct {
	ID          uint          `json:"id"`
	ServerID    uint          `json:"server_id"`
	ParentID    *uint         `json:"parent_id,omitempty"`
	Name        string        `json:"name"`
	Description string        `json:"description"`
	Position    int32         `json:"position"`
	MaxUsers    uint32        `json:"max_users"`
	IsTemporary bool          `json:"is_temporary"`
	Links       []uint32      `json:"links"`
	CryptoMode  string        `json:"crypto_mode,omitempty"`
	Children    []ChannelNode `json:"children,omitempty"`
}

func buildChannelTree(channels []models.Channel, parentID *uint, cryptoModes map[uint32]string) []ChannelNode {
	var out []ChannelNode
	for _, c := range channels {
		if (parentID == nil && c.ParentID == nil) || (parentID != nil && c.ParentID != nil && *c.ParentID == *parentID) {
			n := ChannelNode{
				ID:          c.ID,
				ServerID:    c.ServerID,
				ParentID:    c.ParentID,
				Name:        c.Name,
				Description: c.Description,
				Position:    c.Position,
				MaxUsers:    c.MaxUsers,
				IsTemporary: c.IsTemporary,
				Links:       append([]uint32(nil), c.Links...),
				CryptoMode:  cryptoModes[uint32(c.ID)],
				Children:    buildChannelTree(channels, ptr(c.ID), cryptoModes),
			}
			out = append(out, n)
		}
	}
	return out
}

func ptr(u uint) *uint { return &u }

// GetUsers returns connected Mumble users for a server.
func (h *ServerHandler) GetUsers(w http.ResponseWriter, r *http.Request) {
	includeSensitive := false
	if claims, ok := r.Context().Value(auth.ClaimsKey).(*auth.Claims); ok && claims != nil && claims.Role == "admin" {
		includeSensitive = true
	}

	var users interface{} = []struct{}{}
	if h.connectedUsers != nil {
		idStr := chi.URLParam(r, "id")
		serverID, _ := strconv.ParseUint(idStr, 10, 32)
		users = h.connectedUsers.ListConnected(uint(serverID), h.db, includeSensitive)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(users)
}

// KickUser kicks a connected user.
func (h *ServerHandler) KickUser(w http.ResponseWriter, r *http.Request) {
	h.doUserAction(w, r, "kick", func(actioner ConnectedUserActioner, serverID uint, sessionID uint32, reason string) bool {
		return actioner.Kick(serverID, sessionID, reason)
	})
}

// MuteUser mutes or unmutes a connected user.
func (h *ServerHandler) MuteUser(w http.ResponseWriter, r *http.Request) {
	if h.userActioner == nil {
		http.Error(w, `{"error":"user actions not available"}`, http.StatusNotImplemented)
		return
	}
	serverIDStr := chi.URLParam(r, "id")
	sessionIDStr := chi.URLParam(r, "sessionId")
	serverID, err := strconv.ParseUint(serverIDStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid server id"}`, http.StatusBadRequest)
		return
	}
	sessionID, err := strconv.ParseUint(sessionIDStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid session id"}`, http.StatusBadRequest)
		return
	}
	var body struct {
		Mute bool `json:"mute"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}
	if !h.userActioner.Mute(uint(serverID), uint32(sessionID), body.Mute) {
		http.Error(w, `{"error":"user not found"}`, http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// BanUser bans and kicks a connected user.
func (h *ServerHandler) BanUser(w http.ResponseWriter, r *http.Request) {
	h.doUserAction(w, r, "ban", func(actioner ConnectedUserActioner, serverID uint, sessionID uint32, reason string) bool {
		return actioner.BanAndKick(serverID, sessionID, reason)
	})
}

func (h *ServerHandler) doUserAction(w http.ResponseWriter, r *http.Request, action string, fn func(ConnectedUserActioner, uint, uint32, string) bool) {
	if h.userActioner == nil {
		http.Error(w, `{"error":"user actions not available"}`, http.StatusNotImplemented)
		return
	}
	serverIDStr := chi.URLParam(r, "id")
	sessionIDStr := chi.URLParam(r, "sessionId")
	serverID, err := strconv.ParseUint(serverIDStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid server id"}`, http.StatusBadRequest)
		return
	}
	sessionID, err := strconv.ParseUint(sessionIDStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid session id"}`, http.StatusBadRequest)
		return
	}
	reason := ""
	if r.Body != nil {
		var body struct {
			Reason string `json:"reason"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		reason = body.Reason
	}
	if !fn(h.userActioner, uint(serverID), uint32(sessionID), reason) {
		http.Error(w, `{"error":"user not found"}`, http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Status returns overall server statistics.
func (h *ServerHandler) Status(w http.ResponseWriter, r *http.Request) {
	var serverCount, channelCount int64
	if err := h.db.Model(&models.VirtualServer{}).Where("id = ?", database.DefaultVirtualServerID).Count(&serverCount).Error; err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "Failed to count servers", "server_status_unavailable", nil)
		return
	}
	if serverCount != 0 {
		if h.Channels != nil {
			channelCount = int64(len(h.Channels.ListChannels()))
		} else if err := h.db.Model(&models.Channel{}).Where("server_id = ?", database.DefaultVirtualServerID).Count(&channelCount).Error; err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "Failed to count channels", "server_status_unavailable", nil)
			return
		}
	}
	meta, _ := config.LoadMetaConfig(h.db)
	restPort := 64730
	if meta != nil {
		restPort = meta.RESTPort
	}
	resp := map[string]interface{}{
		"status":      "ok",
		"servers":     serverCount,
		"channels":    channelCount,
		"mumble_port": h.metaMumblePort,
		"rest_port":   restPort,
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}
