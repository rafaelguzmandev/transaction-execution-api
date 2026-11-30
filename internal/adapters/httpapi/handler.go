package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

const maxBodyBytes = 1 << 20

// Executor runs POST /transactions (application.Execute).
type Executor interface {
	Execute(ctx context.Context, cmd application.ExecuteCommand) (domain.Transaction, error)
}

// Lister runs GET /transactions (application.List).
type Lister interface {
	List(ctx context.Context, q application.ListQuery) (application.ListResult, error)
}

type handler struct {
	exec   Executor
	list   Lister
	logger *slog.Logger
}

// New returns the transaction routes with access log and recover middleware.
func New(exec Executor, list Lister, clock application.Clock, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	h := &handler{exec: exec, list: list, logger: logger}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /transactions", h.createTransaction)
	mux.HandleFunc("GET /transactions", h.listTransactions)

	// Access log outside recover so it sees the 500.
	return withAccessLog(logger, clock, withRecover(logger, mux))
}

func (h *handler) createTransaction(w http.ResponseWriter, r *http.Request) {
	req, err := decodeJSON[createTransactionRequest](w, r)
	if err != nil {
		h.writeError(w, r, err, domain.Transaction{})
		return
	}

	tx, err := h.exec.Execute(r.Context(), req.command())
	if tx.IsResolved() {
		h.logOutcome(r.Context(), tx, err)
	}
	if err != nil {
		h.writeError(w, r, err, tx)
		return
	}
	h.writeJSON(w, r, http.StatusCreated, newTransactionResponse(tx))
}

func (h *handler) listTransactions(w http.ResponseWriter, r *http.Request) {
	q, err := parseListQuery(r.URL.Query())
	if err != nil {
		h.writeError(w, r, err, domain.Transaction{})
		return
	}

	res, err := h.list.List(r.Context(), q)
	if err != nil {
		if errors.Is(err, application.ErrQueryTimeout) {
			h.loggerFor(r.Context()).Warn("list query timed out", "error", err)
		}
		h.writeError(w, r, err, domain.Transaction{})
		return
	}
	h.writeJSON(w, r, http.StatusOK, newPageResponse(res))
}

var (
	errBodyNotObject = errors.New("request body must be a single JSON object")
	errBodyTooLarge  = errors.New("request body must not exceed 1 MiB")
	errBodyNotUTF8   = errors.New("request body must be valid UTF-8")
)

// decodeJSON strictly decodes exactly one JSON object; errors map to 400.
func decodeJSON[T any](w http.ResponseWriter, r *http.Request) (T, error) {
	var zero T
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		return zero, bodyError(err)
	}
	// encoding/json would silently replace invalid UTF-8 with U+FFFD.
	if !utf8.Valid(raw) {
		return zero, bodyError(errBodyNotUTF8)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	// A pointer tells a JSON null from an object.
	var dst *T
	if err := dec.Decode(&dst); err != nil {
		return zero, bodyError(err)
	}
	if dst == nil {
		return zero, bodyError(errBodyNotObject)
	}
	// Reject trailing data.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return zero, bodyError(errBodyNotObject)
	}
	return *dst, nil
}

// bodyError uses fixed messages: the decoder's text names Go types.
func bodyError(err error) error {
	field, msg := "", errBodyNotObject.Error()

	var (
		tooLarge  *http.MaxBytesError
		typeErr   *json.UnmarshalTypeError
		unknownFn string
	)
	switch {
	case errors.As(err, &tooLarge):
		msg = errBodyTooLarge.Error()
	case errors.Is(err, errBodyNotUTF8):
		msg = errBodyNotUTF8.Error()
	case errors.Is(err, domain.ErrInvalidMoney):
		field, msg = "amount", "amount must be a JSON number without exponent and with at most 2 decimals"
	case errors.As(err, &typeErr) && typeErr.Field != "":
		field, msg = typeErr.Field, typeErr.Field+" must be a string"
	case unknownField(err, &unknownFn):
		field, msg = unknownFn, "unknown field "+unknownFn
	}
	return &domain.ValidationError{
		Kind:   domain.ErrInvalidRequest,
		Errors: []domain.FieldError{{Code: domain.CodeInvalidRequest, Field: field, Message: msg}},
	}
}

// unknownField parses `json: unknown field "x"`; encoding/json has no typed error.
func unknownField(err error, name *string) bool {
	rest, ok := strings.CutPrefix(err.Error(), `json: unknown field "`)
	if !ok {
		return false
	}
	*name, ok = strings.CutSuffix(rest, `"`)
	return ok
}

func (h *handler) writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	writeBody(w, h.loggerFor(r.Context()), status, "application/json", v)
}

func writeBody(w http.ResponseWriter, logger *slog.Logger, status int, contentType string, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		logger.Error("encode response", "error", err)
		status, contentType, body = http.StatusInternalServerError, problemContentType, internalProblemBody
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	if _, err := w.Write(body); err != nil {
		logger.Debug("write response", "error", err)
	}
}

func (h *handler) loggerFor(ctx context.Context) *slog.Logger {
	return withRequestIDAttr(ctx, h.logger)
}
