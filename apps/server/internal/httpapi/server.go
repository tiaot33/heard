package httpapi

import (
	"crypto/subtle"
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/tiaot33/heard/apps/server/internal/ingest"
)

const maxMetaPartBytes = 1 << 20 // 1 MiB

type Handler struct {
	svc            *ingest.Service
	authToken      []byte
	maxUploadBytes int64
	logger         *slog.Logger
	mux            *http.ServeMux
}

func NewHandler(svc *ingest.Service, authToken string, maxUploadBytes int64, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	h := &Handler{
		svc:            svc,
		authToken:      []byte(authToken),
		maxUploadBytes: maxUploadBytes,
		logger:         logger,
		mux:            http.NewServeMux(),
	}
	h.mux.HandleFunc("GET /healthz", h.handleHealthz)
	h.mux.HandleFunc("POST /api/v1/ingest/upload", h.requireAuth(h.handleUpload))
	h.mux.HandleFunc("GET /api/v1/jobs/{job_id}", h.requireAuth(h.handleGetJob))
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(token), h.authToken) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r)
	}
}

func (h *Handler) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *Handler) handleUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, h.maxUploadBytes)

	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "expected multipart/form-data request")
		return
	}

	var (
		meta    ingest.Meta
		hasMeta bool
		staged  *ingest.StagedFile
	)
	defer func() {
		if staged != nil {
			staged.Cleanup()
		}
	}()

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if _, isMax := errors.AsType[*http.MaxBytesError](err); isMax {
				writeError(w, http.StatusRequestEntityTooLarge, "upload exceeds maximum allowed size")
				return
			}
			writeError(w, http.StatusBadRequest, "failed reading multipart stream")
			return
		}

		switch part.FormName() {
		case "meta":
			if hasMeta {
				_ = part.Close()
				writeError(w, http.StatusBadRequest, "duplicate meta part")
				return
			}
			raw, readErr := io.ReadAll(io.LimitReader(part, maxMetaPartBytes+1))
			_ = part.Close()
			if readErr != nil {
				if _, isMax := errors.AsType[*http.MaxBytesError](readErr); isMax {
					writeError(w, http.StatusRequestEntityTooLarge, "upload exceeds maximum allowed size")
					return
				}
				writeError(w, http.StatusBadRequest, "failed reading meta part")
				return
			}
			if int64(len(raw)) > maxMetaPartBytes {
				writeError(w, http.StatusBadRequest, "meta part exceeds 1 MiB limit")
				return
			}
			parsed, valErr := ingest.ParseAndValidateMeta(raw)
			if valErr != nil {
				writeError(w, http.StatusBadRequest, valErr.Error())
				return
			}
			meta = parsed
			hasMeta = true

		case "audio":
			if staged != nil {
				_ = part.Close()
				writeError(w, http.StatusBadRequest, "duplicate audio part")
				return
			}
			sf, stageErr := h.svc.StageStream(part, part.FileName())
			_ = part.Close()
			if stageErr != nil {
				if _, isMax := errors.AsType[*http.MaxBytesError](stageErr); isMax {
					writeError(w, http.StatusRequestEntityTooLarge, "upload exceeds maximum allowed size")
					return
				}
				h.logger.Error("stage audio stream failed", "err", stageErr)
				writeError(w, http.StatusInternalServerError, "failed storing uploaded audio")
				return
			}
			staged = sf

		default:
			_, _ = io.Copy(io.Discard, part)
			_ = part.Close()
		}
	}

	if !hasMeta {
		writeError(w, http.StatusBadRequest, "missing required meta part")
		return
	}
	if staged == nil {
		writeError(w, http.StatusBadRequest, "missing required audio part")
		return
	}

	res, err := h.svc.IngestStaged(r.Context(), meta, staged)
	if err != nil {
		if valErr, ok := errors.AsType[*ingest.ValidationError](err); ok {
			writeError(w, http.StatusBadRequest, valErr.Error())
			return
		}
		h.logger.Error("ingest staged audio failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal server error")
		return
	}

	status := http.StatusCreated
	if res.Deduplicated {
		status = http.StatusOK
	}
	writeJSON(w, status, res)
}

func (h *Handler) handleGetJob(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("job_id")
	if strings.TrimSpace(jobID) == "" {
		writeError(w, http.StatusBadRequest, "job_id is required")
		return
	}

	job, err := h.svc.GetJob(r.Context(), jobID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "job not found")
			return
		}
		h.logger.Error("get job failed", "job_id", jobID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal server error")
		return
	}

	writeJSON(w, http.StatusOK, job)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, `{"error":"encode response failed"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
