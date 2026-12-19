package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/dchote/go-mumble-server/internal/auth"
	"github.com/dchote/go-mumble-server/internal/database"
	"github.com/dchote/go-mumble-server/internal/database/models"
	"github.com/dchote/go-mumble-server/internal/httputil"
	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"
)

// RegisteredUserHandler handles Mumble registered-user REST endpoints.
type RegisteredUserHandler struct {
	db *gorm.DB
	// OnDelete optionally synchronizes the active instance's persisted
	// unregister with Core session revocation. Call persist under the Core
	// identity guard, and revoke that ID only after persist returns nil.
	// An already-unregistered ID is a successful, idempotent deletion.
	OnDelete func(ctx context.Context, userID uint32, persist func() error) error
	// OnUpdate validates and publishes a canonical rename through Core. It
	// must not publish the change until persist has committed successfully.
	OnUpdate func(ctx context.Context, userID uint32, changes database.RegisteredUserUpdate, persist func() error) error
}

// NewRegisteredUserHandler creates a RegisteredUserHandler.
func NewRegisteredUserHandler(db *gorm.DB) *RegisteredUserHandler {
	return &RegisteredUserHandler{db: db}
}

// List returns registered users for a server.
func (h *RegisteredUserHandler) List(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	serverID, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid server id"}`, http.StatusBadRequest)
		return
	}
	store := database.NewRegisteredUserStore(h.db, uint(serverID))
	users, err := store.List(r.Context())
	if err != nil {
		writeRegisteredUserStoreError(w, err, "failed to list users")
		return
	}
	type resp struct {
		ID            uint   `json:"id"`
		UserID        int32  `json:"user_id"`
		Name          string `json:"name"`
		Email         string `json:"email"`
		LastChannelID uint32 `json:"last_channel_id"`
	}
	out := make([]resp, 0, len(users))
	for _, u := range users {
		out = append(out, resp{
			ID: u.ID, UserID: u.UserID, Name: u.Name, Email: u.Email, LastChannelID: u.LastChannelID,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

// Create registers a new user.
func (h *RegisteredUserHandler) Create(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	serverID, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid server id"}`, http.StatusBadRequest)
		return
	}
	var body struct {
		Name     string `json:"name"`
		Password string `json:"password"`
		Email    string `json:"email"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}
	if body.Name == "" {
		http.Error(w, `{"error":"name is required"}`, http.StatusBadRequest)
		return
	}
	if body.Password == "" {
		http.Error(w, `{"error":"password is required"}`, http.StatusBadRequest)
		return
	}
	passwordHash, err := auth.HashArgon2id(body.Password)
	if err != nil {
		http.Error(w, `{"error":"failed to hash password"}`, http.StatusInternalServerError)
		return
	}
	store := database.NewRegisteredUserStore(h.db, uint(serverID))
	user, err := store.Create(r.Context(), models.RegisteredUser{
		Name: body.Name, PasswordHash: passwordHash, Email: body.Email,
	})
	if err != nil {
		writeRegisteredUserStoreError(w, err, "failed to create user")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"id": user.ID, "user_id": user.UserID, "name": user.Name, "email": user.Email,
	})
}

// Update updates a registered user.
func (h *RegisteredUserHandler) Update(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	serverID, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid server id"}`, http.StatusBadRequest)
		return
	}
	userIDStr := chi.URLParam(r, "userId")
	userID, err := strconv.ParseInt(userIDStr, 10, 32)
	if err != nil || userID <= 0 {
		writeRegisteredUserStoreError(w, database.ErrRegisteredUserInvalidID, "invalid user id")
		return
	}
	var body struct {
		Name     *string `json:"name"`
		Password *string `json:"password"`
		Email    *string `json:"email"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}
	changes := database.RegisteredUserUpdate{Name: body.Name, Email: body.Email}
	if body.Password != nil && *body.Password != "" {
		hash, err := auth.HashArgon2id(*body.Password)
		if err != nil {
			http.Error(w, `{"error":"failed to hash password"}`, http.StatusInternalServerError)
			return
		}
		changes.PasswordHash = &hash
	}
	store := database.NewRegisteredUserStore(h.db, uint(serverID))
	persist := func() error { return store.Update(r.Context(), uint32(userID), changes) }
	if h.OnUpdate != nil && uint(serverID) == database.DefaultVirtualServerID {
		err = h.OnUpdate(r.Context(), uint32(userID), changes, persist)
	} else {
		err = persist()
	}
	if err != nil {
		writeRegisteredUserStoreError(w, err, "failed to update user")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Delete unregisters a user.
func (h *RegisteredUserHandler) Delete(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	serverID, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid server id"}`, http.StatusBadRequest)
		return
	}
	userIDStr := chi.URLParam(r, "userId")
	userID, err := strconv.ParseInt(userIDStr, 10, 32)
	if err != nil || userID <= 0 {
		writeRegisteredUserStoreError(w, database.ErrRegisteredUserInvalidID, "invalid user id")
		return
	}
	store := database.NewRegisteredUserStore(h.db, uint(serverID))
	persist := func() error { return store.Unregister(r.Context(), uint32(userID)) }
	if h.OnDelete != nil && uint(serverID) == database.DefaultVirtualServerID {
		err = h.OnDelete(r.Context(), uint32(userID), persist)
	} else {
		err = persist()
	}
	if err != nil {
		writeRegisteredUserStoreError(w, err, "failed to delete user")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeRegisteredUserStoreError(w http.ResponseWriter, err error, fallback string) {
	switch {
	case errors.Is(err, database.ErrRegisteredUserInvalidID):
		httputil.WriteError(w, http.StatusBadRequest, "invalid user id", "invalid_registered_user_id", nil)
	case errors.Is(err, database.ErrRegisteredUserInvalidName):
		httputil.WriteError(w, http.StatusBadRequest, "invalid user name", "invalid_registered_user_name", nil)
	case errors.Is(err, gorm.ErrRecordNotFound):
		httputil.WriteError(w, http.StatusNotFound, "user not found", "registered_user_not_found", nil)
	case errors.Is(err, database.ErrRegisteredUserNameInUse):
		httputil.WriteError(w, http.StatusConflict, "user name already in use", "registered_user_name_in_use", nil)
	case errors.Is(err, database.ErrRegisteredUserIDExhausted):
		httputil.WriteError(w, http.StatusConflict, "registered user ID space exhausted", "registered_user_id_exhausted", nil)
	case errors.Is(err, database.ErrRegisteredUserStoreBusy):
		w.Header().Set("Retry-After", "1")
		httputil.WriteError(w, http.StatusServiceUnavailable, "registered user store busy; retry the request", "registered_user_store_busy", nil)
	default:
		httputil.WriteError(w, http.StatusInternalServerError, fallback, "registered_user_store_error", nil)
	}
}
