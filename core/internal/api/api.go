package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/Mavericksystem/warden/core/internal/intents"
	"github.com/Mavericksystem/warden/core/internal/ledger"
	"github.com/Mavericksystem/warden/core/internal/policystore"
)

const maxBodyBytes = 64 << 10

type IntentService interface {
	Create(ctx context.Context, in intents.CreateInput) (intents.Intent, error)
	Get(ctx context.Context, id string) (intents.Intent, error)
}

type Server struct {
	svc IntentService
	log *slog.Logger
}

func New(svc IntentService, log *slog.Logger) http.Handler {
	if log == nil {
		log = slog.Default()
	}
	s := &Server{svc: svc, log: log}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /intents", s.createIntent)
	mux.HandleFunc("GET /intents/{id}", s.getIntent)
	mux.HandleFunc("GET /healthz", s.healthz)
	return s.accessLog(s.recoverer(mux))
}

type createRequest struct {
	AgentID        string `json:"agent_id"`
	BudgetID       string `json:"budget_id"`
	IdempotencyKey string `json:"idempotency_key"`
	AmountMinor    int64  `json:"amount_minor"`
	Currency       string `json:"currency"`
	Merchant       string `json:"merchant"`
	Recipient      string `json:"recipient"`
	Goal           string `json:"goal"`
	// Item, Quantity and SellerText are what the AI check reads. Without item and
	// quantity the AI check cannot run and the intent goes to a human.
	Item       string `json:"item"`
	Quantity   int    `json:"quantity"`
	SellerText string `json:"seller_text"`
}

// intentResponse leaves out seller_text on purpose: it is attacker controlled,
// can be large, and the caller already has it.
type intentResponse struct {
	ID             string `json:"id"`
	AgentID        string `json:"agent_id"`
	BudgetID       string `json:"budget_id"`
	AmountMinor    int64  `json:"amount_minor"`
	State          string `json:"state"`
	Currency       string `json:"currency"`
	Merchant       string `json:"merchant"`
	Recipient      string `json:"recipient"`
	Goal           string `json:"goal"`
	Item           string `json:"item"`
	Quantity       int    `json:"quantity"`
	IdempotencyKey string `json:"idempotency_key"`
	Version        int64  `json:"version"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
}

func toResponse(in intents.Intent) intentResponse {
	return intentResponse{
		ID:             in.ID,
		AgentID:        in.AgentID,
		BudgetID:       in.BudgetID,
		AmountMinor:    in.AmountMinor,
		State:          string(in.State),
		Currency:       in.Currency,
		Merchant:       in.Merchant,
		Recipient:      in.Recipient,
		Goal:           in.Goal,
		Item:           in.Item,
		Quantity:       in.Quantity,
		IdempotencyKey: in.IdempotencyKey,
		Version:        in.Version,
		CreatedAt:      in.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
		UpdatedAt:      in.UpdatedAt.Format("2006-01-02T15:04:05Z07:00"),
	}
}

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) createIntent(w http.ResponseWriter, r *http.Request) {
	var req createRequest
	if err := decodeJSON(w, r, &req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "request body is too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	got, err := s.svc.Create(r.Context(), intents.CreateInput{
		AgentID:        req.AgentID,
		BudgetID:       req.BudgetID,
		IdempotencyKey: req.IdempotencyKey,
		AmountMinor:    req.AmountMinor,
		Currency:       req.Currency,
		Merchant:       req.Merchant,
		Recipient:      req.Recipient,
		Goal:           req.Goal,
		Item:           req.Item,
		Quantity:       req.Quantity,
		SellerText:     req.SellerText,
	})
	if err != nil {
		s.writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toResponse(got))
}

func (s *Server) getIntent(w http.ResponseWriter, r *http.Request) {
	got, err := s.svc.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toResponse(got))
}

func (s *Server) writeServiceError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, intents.ErrInvalidInput):
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, ledger.ErrBudgetNotFound):
		writeError(w, http.StatusNotFound, "budget_not_found", "budget not found")
	case errors.Is(err, intents.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "intent not found")
	case errors.Is(err, intents.ErrIdempotencyConflict):
		writeError(w, http.StatusConflict, "idempotency_conflict", err.Error())
	case errors.Is(err, intents.ErrStateConflict):
		writeError(w, http.StatusConflict, "state_conflict", "the intent changed concurrently, retry the same request")
	case errors.Is(err, policystore.ErrNoPolicy):
		writeError(w, http.StatusForbidden, "no_policy",
			"this agent has no policy on this budget, nothing was decided, retry the same request once a policy exists")
	default:
		s.log.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("request body is empty")
		}
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return err
		}
		return errors.New("request body must contain a single JSON object")
	}
	return nil
}

type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorBody{Error: errorDetail{Code: code, Message: message}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (s *Server) accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.log.Info("request",
			"method", r.Method, "path", r.URL.Path, "status", rec.status,
			"duration_ms", time.Since(start).Milliseconds())
	})
}

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler {
					panic(rec)
				}
				s.log.Error("handler panic", "panic", fmt.Sprint(rec),
					"method", r.Method, "path", r.URL.Path, "stack", string(debug.Stack()))
				writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}
