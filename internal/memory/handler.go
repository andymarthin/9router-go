package memory

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"9router/proxy/internal/handlerutil"
)

// RegisterRoutes mounts the /api/memory/* REST management endpoints on r.
func RegisterRoutes(r chi.Router, engine *Engine) {
	h := &apiHandler{engine: engine}
	r.Get("/api/memory", h.handleList)
	r.Get("/api/memory/search", h.handleSearch)
	r.Post("/api/memory/pin", h.handlePin)
	r.Get("/api/memory/stats", h.handleStats)
	r.Get("/api/memory/config", h.handleGetConfig)
	r.Patch("/api/memory/config", h.handlePatchConfig)
	r.Patch("/api/memory/{id}", h.handlePatchMemory)
	r.Delete("/api/memory/{id}", h.handleDeleteMemory)
}

type apiHandler struct {
	engine *Engine
}

func (h *apiHandler) ready(w http.ResponseWriter) bool {
	if h == nil || h.engine == nil || h.engine.Store() == nil {
		handlerutil.WriteJSONError(w, http.StatusServiceUnavailable, "memory engine is not initialized")
		return false
	}
	return true
}

func (h *apiHandler) handleList(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w) {
		return
	}
	q := r.URL.Query()
	filter, err := parseListFilter(q.Get("project_id"), q.Get("scope"), q.Get("limit"), q.Get("offset"))
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	store := h.engine.Store()
	memories, err := store.List(r.Context(), filter)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if memories == nil {
		memories = []MemoryRecord{}
	}

	projects, err := store.ListProjects(r.Context())
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if projects == nil {
		projects = []string{}
	}

	handlerutil.WriteJSON(w, http.StatusOK, MemoryListResponse{
		Memories: memories,
		Projects: projects,
		Total:    len(memories),
	})
}

func (h *apiHandler) handleSearch(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w) {
		return
	}
	q := r.URL.Query()
	filter, err := parseListFilter(q.Get("project_id"), q.Get("scope"), q.Get("limit"), q.Get("offset"))
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	filter.Query = strings.TrimSpace(q.Get("q"))

	memories, err := h.engine.Store().Search(r.Context(), filter)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if memories == nil {
		memories = []MemoryRecord{}
	}

	handlerutil.WriteJSON(w, http.StatusOK, MemorySearchResponse{
		Query:    filter.Query,
		Memories: memories,
		Total:    len(memories),
	})
}

func (h *apiHandler) handlePin(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w) {
		return
	}
	var req PinMemoryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "invalid JSON request body")
		return
	}

	store := h.engine.Store()
	id := strings.TrimSpace(req.ID)
	if id != "" {
		pinned := true
		patch := UpdateMemoryInput{Pinned: &pinned}
		if req.Scope != "" {
			if !req.Scope.IsValid() {
				handlerutil.WriteJSONError(w, http.StatusBadRequest, ErrInvalidScope.Error())
				return
			}
			scope := req.Scope
			patch.Scope = &scope
		}
		if strings.TrimSpace(req.Content) != "" {
			c := req.Content
			patch.Content = &c
		}
		if req.Tags != nil {
			tags := req.Tags
			patch.Tags = &tags
		}
		rec, err := store.Update(r.Context(), id, patch)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		handlerutil.WriteJSON(w, http.StatusOK, MemoryItemResponse{Memory: *rec})
		return
	}

	if strings.TrimSpace(req.Content) == "" {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, ErrEmptyContent.Error())
		return
	}
	scope := req.Scope
	if scope == "" {
		scope = ScopePinned
	} else if !scope.IsValid() {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, ErrInvalidScope.Error())
		return
	}
	projectID := strings.TrimSpace(req.ProjectID)
	if projectID == "" {
		projectID = DefaultProjectID
	}

	rec, err := store.Upsert(r.Context(), UpsertMemoryInput{
		ProjectID: projectID,
		Scope:     scope,
		Content:   req.Content,
		Tags:      req.Tags,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	handlerutil.WriteJSON(w, http.StatusCreated, MemoryItemResponse{Memory: *rec})
}

func (h *apiHandler) handlePatchMemory(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w) {
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "missing memory id")
		return
	}

	var req PatchMemoryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "invalid JSON request body")
		return
	}
	if req.Scope != nil && !req.Scope.IsValid() {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, ErrInvalidScope.Error())
		return
	}
	if req.Content != nil && strings.TrimSpace(*req.Content) == "" {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, ErrEmptyContent.Error())
		return
	}

	rec, err := h.engine.Store().Update(r.Context(), id, UpdateMemoryInput{
		Content: req.Content,
		Tags:    req.Tags,
		Pinned:  req.Pinned,
		Scope:   req.Scope,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	handlerutil.WriteJSON(w, http.StatusOK, MemoryItemResponse{Memory: *rec})
}

func (h *apiHandler) handleDeleteMemory(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w) {
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "missing memory id")
		return
	}

	if err := h.engine.Store().Delete(r.Context(), id); err != nil {
		writeStoreError(w, err)
		return
	}
	handlerutil.WriteJSON(w, http.StatusOK, MemoryDeleteResponse{
		Deleted: true,
		ID:      id,
	})
}

func (h *apiHandler) handleStats(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w) {
		return
	}
	projectID := strings.TrimSpace(r.URL.Query().Get("project_id"))
	stats, err := h.engine.Store().GetStats(r.Context(), projectID)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if stats == nil {
		stats = &StatsSummary{Projects: []ProjectStats{}}
	}
	if stats.Projects == nil {
		stats.Projects = []ProjectStats{}
	}
	handlerutil.WriteJSON(w, http.StatusOK, stats)
}

func (h *apiHandler) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w) {
		return
	}
	handlerutil.WriteJSON(w, http.StatusOK, h.engine.GetConfig())
}

func (h *apiHandler) handlePatchConfig(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w) {
		return
	}
	var req PatchConfigRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "invalid JSON request body")
		return
	}
	cfg, err := h.engine.UpdateConfig(r.Context(), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	handlerutil.WriteJSON(w, http.StatusOK, cfg)
}

func parseListFilter(projectID, rawScope, rawLimit, rawOffset string) (ListFilter, error) {
	filter := ListFilter{
		ProjectID: strings.TrimSpace(projectID),
	}
	if s := strings.TrimSpace(rawScope); s != "" && !strings.EqualFold(s, "all") {
		parsed, ok := ParseScope(s)
		if !ok {
			return ListFilter{}, ErrInvalidScope
		}
		filter.Scope = parsed
	}
	if s := strings.TrimSpace(rawLimit); s != "" {
		v, err := strconv.Atoi(s)
		if err != nil || v < 0 {
			return ListFilter{}, errors.New("limit must be a non-negative integer")
		}
		filter.Limit = v
	}
	if s := strings.TrimSpace(rawOffset); s != "" {
		v, err := strconv.Atoi(s)
		if err != nil || v < 0 {
			return ListFilter{}, errors.New("offset must be a non-negative integer")
		}
		filter.Offset = v
	}
	return filter, nil
}

func writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrMemoryNotFound):
		handlerutil.WriteJSONError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrInvalidScope), errors.Is(err, ErrInvalidConfig), errors.Is(err, ErrEmptyContent):
		handlerutil.WriteJSONError(w, http.StatusBadRequest, err.Error())
	default:
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, err.Error())
	}
}
