package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

// PersonalizationStore is the persistence contract for /v1/profile, /v1/saved,
// and /v1/events. Satisfied by *store.PostgresStore.
type PersonalizationStore interface {
	GetUserProfile(ctx context.Context, principalID string) ([]byte, bool, error)
	UpsertUserProfile(ctx context.Context, principalID, authProvider string, profileJSON []byte) error
	ListSavedRepositories(ctx context.Context, principalID string, limit int) ([]store.SavedRepoRecord, error)
	UpsertSavedRepository(ctx context.Context, principalID, authProvider string, repoID int64, slug string, snapshotJSON []byte) error
	DeleteSavedRepository(ctx context.Context, principalID, slug string) error
	InsertTriageEvent(ctx context.Context, principalID, authProvider string, repoID int64, slug, action string, reasons []string) error
}

var allowedEventReasons = map[string]bool{
	"setup_too_heavy":    true,
	"wrong_stack":        true,
	"not_my_domain":      true,
	"too_complex":        true,
	"already_know":       true,
	"great_fit":          true,
	"good_first_project": true,
}

var allowedProjectTypes = map[string]bool{
	"frontend": true,
	"backend":  true,
	"library":  true,
	"cli":      true,
	"mobile":   true,
}

func writePersonalizationJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if payload != nil {
		_ = json.NewEncoder(w).Encode(payload)
	}
}

func writePersonalizationError(w http.ResponseWriter, status int, code, msg string) {
	writePersonalizationJSON(w, status, map[string]string{"error": msg, "code": code})
}

func requirePrincipal(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	p, ok := auth.FromContext(r.Context())
	if !ok {
		writePersonalizationError(w, http.StatusUnauthorized, "authentication_required", "Sign in to continue.")
		return auth.Principal{}, false
	}
	return p, true
}

func readBoundedJSON(r *http.Request, maxBytes int64, dst any) error {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > maxBytes {
		return io.ErrShortBuffer
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func normalizeStringList(values []string, maxItems, maxLen int) ([]string, bool) {
	if len(values) > maxItems {
		return nil, false
	}
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		if len(v) > maxLen {
			return nil, false
		}
		key := strings.ToLower(v)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, v)
	}
	return out, true
}

func handleGetProfile(ps PersonalizationStore) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, ok := requirePrincipal(w, r)
		if !ok {
			return
		}
		if ps == nil {
			writePersonalizationJSON(w, http.StatusOK, apimodel.Profile{})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		raw, found, err := ps.GetUserProfile(ctx, principal.ID)
		if err != nil {
			writePersonalizationError(w, http.StatusServiceUnavailable, "storage_unavailable", "Profile storage is temporarily unavailable.")
			return
		}
		if !found || len(raw) == 0 {
			writePersonalizationJSON(w, http.StatusOK, apimodel.Profile{})
			return
		}
		var profile apimodel.Profile
		if err := json.Unmarshal(raw, &profile); err != nil {
			writePersonalizationJSON(w, http.StatusOK, apimodel.Profile{})
			return
		}
		writePersonalizationJSON(w, http.StatusOK, profile)
	})
}

func handlePutProfile(ps PersonalizationStore) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, ok := requirePrincipal(w, r)
		if !ok {
			return
		}
		var p apimodel.Profile
		if err := readBoundedJSON(r, 32<<10, &p); err != nil {
			writePersonalizationError(w, http.StatusUnprocessableEntity, "validation_error", "Invalid developer profile payload.")
			return
		}
		if !p.Mix.Valid() || !p.Experience.Valid() || !p.TimePerWeek.Valid() {
			writePersonalizationError(w, http.StatusUnprocessableEntity, "validation_error", "Invalid profile option value.")
			return
		}
		var valid bool
		if p.Known, valid = normalizeStringList(p.Known, 30, 80); !valid {
			writePersonalizationError(w, http.StatusUnprocessableEntity, "validation_error", "Invalid known technologies list.")
			return
		}
		if p.Learning, valid = normalizeStringList(p.Learning, 30, 80); !valid {
			writePersonalizationError(w, http.StatusUnprocessableEntity, "validation_error", "Invalid learning technologies list.")
			return
		}
		if p.Domains, valid = normalizeStringList(p.Domains, 30, 80); !valid {
			writePersonalizationError(w, http.StatusUnprocessableEntity, "validation_error", "Invalid domains list.")
			return
		}
		if p.Goals, valid = normalizeStringList(p.Goals, 10, 80); !valid {
			writePersonalizationError(w, http.StatusUnprocessableEntity, "validation_error", "Invalid goals list.")
			return
		}
		if p.ProjectTypes, valid = normalizeStringList(p.ProjectTypes, 10, 40); !valid {
			writePersonalizationError(w, http.StatusUnprocessableEntity, "validation_error", "Invalid project types list.")
			return
		}
		for i, pt := range p.ProjectTypes {
			lower := strings.ToLower(pt)
			if !allowedProjectTypes[lower] {
				writePersonalizationError(w, http.StatusUnprocessableEntity, "validation_error", "Unsupported project type.")
				return
			}
			p.ProjectTypes[i] = lower
		}
		if ps != nil {
			encoded, err := json.Marshal(p)
			if err != nil {
				writePersonalizationError(w, http.StatusInternalServerError, "encode_error", "Could not encode profile.")
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			defer cancel()
			if err := ps.UpsertUserProfile(ctx, principal.ID, principal.Kind, encoded); err != nil {
				writePersonalizationError(w, http.StatusServiceUnavailable, "storage_unavailable", "Profile storage is temporarily unavailable.")
				return
			}
		}
		writePersonalizationJSON(w, http.StatusOK, p)
	})
}

func handleGetSaved(ps PersonalizationStore) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, ok := requirePrincipal(w, r)
		if !ok {
			return
		}
		items := make([]apimodel.RepoPreview, 0)
		if ps != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			defer cancel()
			rows, err := ps.ListSavedRepositories(ctx, principal.ID, 200)
			if err != nil {
				writePersonalizationError(w, http.StatusServiceUnavailable, "storage_unavailable", "Saved shortlist storage is temporarily unavailable.")
				return
			}
			for _, row := range rows {
				var repo apimodel.RepoPreview
				if json.Unmarshal(row.SnapshotJSON, &repo) == nil && repo.Slug != "" {
					items = append(items, repo)
				}
			}
		}
		writePersonalizationJSON(w, http.StatusOK, map[string]any{"items": items})
	})
}

func handlePutSaved(ps PersonalizationStore) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, ok := requirePrincipal(w, r)
		if !ok {
			return
		}
		owner, name := r.PathValue("owner"), r.PathValue("name")
		if !preview.ValidIdentity(owner, name) {
			writePersonalizationError(w, http.StatusBadRequest, "invalid_repository", "Invalid repository identity.")
			return
		}
		var repo apimodel.RepoPreview
		raw, err := io.ReadAll(io.LimitReader(r.Body, (64<<10)+1))
		if err != nil || len(raw) > 64<<10 || json.Unmarshal(raw, &repo) != nil {
			writePersonalizationError(w, http.StatusUnprocessableEntity, "validation_error", "Invalid repository snapshot.")
			return
		}
		slug := owner + "/" + name
		if repo.Slug == "" {
			repo.Slug = slug
		}
		if !strings.EqualFold(repo.Slug, slug) {
			writePersonalizationError(w, http.StatusUnprocessableEntity, "validation_error", "Repository snapshot slug does not match path.")
			return
		}
		if repo.ID == "" {
			repo.ID = repo.Slug
		}
		if repo.Owner == "" {
			repo.Owner = owner
		}
		if repo.Name == "" {
			repo.Name = name
		}
		if ps != nil {
			encoded, err := json.Marshal(repo)
			if err != nil {
				writePersonalizationError(w, http.StatusInternalServerError, "encode_error", "Could not encode repository snapshot.")
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			defer cancel()
			if err := ps.UpsertSavedRepository(ctx, principal.ID, principal.Kind, repo.GitHubID, repo.Slug, encoded); err != nil {
				writePersonalizationError(w, http.StatusServiceUnavailable, "storage_unavailable", "Saved shortlist storage is temporarily unavailable.")
				return
			}
		}
		writePersonalizationJSON(w, http.StatusOK, repo)
	})
}

func handleDeleteSaved(ps PersonalizationStore) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, ok := requirePrincipal(w, r)
		if !ok {
			return
		}
		owner, name := r.PathValue("owner"), r.PathValue("name")
		if !preview.ValidIdentity(owner, name) {
			writePersonalizationError(w, http.StatusBadRequest, "invalid_repository", "Invalid repository identity.")
			return
		}
		if ps != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			defer cancel()
			if err := ps.DeleteSavedRepository(ctx, principal.ID, owner+"/"+name); err != nil {
				writePersonalizationError(w, http.StatusServiceUnavailable, "storage_unavailable", "Saved shortlist storage is temporarily unavailable.")
				return
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
	})
}

func handlePostEvents(ps PersonalizationStore) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, ok := requirePrincipal(w, r)
		if !ok {
			return
		}
		var ev apimodel.Event
		if err := readBoundedJSON(r, 8<<10, &ev); err != nil {
			writePersonalizationError(w, http.StatusUnprocessableEntity, "validation_error", "Invalid triage event payload.")
			return
		}
		owner, name, hasSlash := strings.Cut(strings.TrimSpace(ev.RepoID), "/")
		if !hasSlash || !preview.ValidIdentity(owner, name) || !ev.Action.Valid() {
			writePersonalizationError(w, http.StatusUnprocessableEntity, "validation_error", "Invalid repository or event action.")
			return
		}
		reasons, valid := normalizeStringList(ev.Reasons, 4, 40)
		if !valid {
			writePersonalizationError(w, http.StatusUnprocessableEntity, "validation_error", "Too many event reasons.")
			return
		}
		for i, reason := range reasons {
			lower := strings.ToLower(reason)
			if !allowedEventReasons[lower] {
				writePersonalizationError(w, http.StatusUnprocessableEntity, "validation_error", "Unsupported event reason tag.")
				return
			}
			reasons[i] = lower
		}
		if ps != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			defer cancel()
			if err := ps.InsertTriageEvent(ctx, principal.ID, principal.Kind, 0, owner+"/"+name, string(ev.Action), reasons); err != nil {
				writePersonalizationError(w, http.StatusServiceUnavailable, "storage_unavailable", "Event storage is temporarily unavailable.")
				return
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
	})
}
