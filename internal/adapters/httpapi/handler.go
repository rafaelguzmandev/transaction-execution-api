package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

// maxBodyBytes caps the request body (NFR-04).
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

// New returns the HTTP API: the transaction routes wrapped in the request-id,
// access-log and recover middleware. clock only measures request durations.
// A nil logger discards the logs.
func New(exec Executor, list Lister, clock application.Clock, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	h := &handler{exec: exec, list: list, logger: logger}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /transactions", h.createTransaction)
	mux.HandleFunc("GET /transactions", h.listTransactions)

	// Outermost first: the id exists before anything logs, and the access
	// log sees the 500 written by recover.
	return withRequestID(withAccessLog(logger, clock, withRecover(logger, mux)))
}

// createTransaction decodes the body and hands it to the use case. All the
// validation beyond JSON syntax and types lives in the domain.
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
			// Mapped to a 503, but still worth an operator's attention.
			h.loggerFor(r.Context()).Warn("list query timed out", "error", err)
		}
		h.writeError(w, r, err, domain.Transaction{})
		return
	}
	h.writeJSON(w, r, http.StatusOK, newPageResponse(res))
}

// Errors of the body itself, before any field is looked at.
var (
	errBodyNotObject = errors.New("request body must be a single JSON object")
	errBodyTooLarge  = errors.New("request body must not exceed 1 MiB")
	errBodyNotUTF8   = errors.New("request body must be valid UTF-8")
)

// keyError is a top-level key that is unknown, cased differently from the
// DTO, or repeated. It carries the offending name so the client can fix it.
type keyError struct {
	field, msg string
}

func (e *keyError) Error() string { return e.msg }

// decodeJSON decodes exactly one JSON object as a T, rejecting invalid UTF-8,
// keys that are not exactly a field of T (M-02), duplicated keys, trailing
// data and bodies over maxBodyBytes. Errors are returned as a format
// *domain.ValidationError so they map to 400 like any other.
func decodeJSON[T any](w http.ResponseWriter, r *http.Request) (T, error) {
	var zero T
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		return zero, bodyError(err)
	}
	// encoding/json would silently replace invalid UTF-8 with U+FFFD, so the
	// text stored would not be the text received (C-01).
	if !utf8.Valid(raw) {
		return zero, bodyError(errBodyNotUTF8)
	}
	// encoding/json matches keys case-insensitively and lets the last
	// duplicate win, so two parsers could read different amounts from the
	// same body (M-02). The keys are checked first, then decoded as usual.
	if err := checkKeys(raw, jsonFieldNames[T]()); err != nil {
		return zero, bodyError(err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	// Redundant after checkKeys; kept as a second line of defence.
	dec.DisallowUnknownFields()

	// Decoding into a pointer tells a JSON null (pointer left nil) from an
	// object: encoding/json would silently accept null into a struct.
	var dst *T
	if err := dec.Decode(&dst); err != nil {
		return zero, bodyError(err)
	}
	if dst == nil {
		return zero, bodyError(errBodyNotObject)
	}
	// A second Decode must hit EOF: anything else is a second value or garbage.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return zero, bodyError(errBodyNotObject)
	}
	return *dst, nil
}

// checkKeys walks the keys of the top-level object in raw and fails on the
// first one that is not in allowed (exact, case-sensitive match) or that was
// already seen. Values are skipped as raw bytes, so numbers never go through
// float64. A body that is not an object is left for the decode to reject.
func checkKeys(raw []byte, allowed map[string]bool) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return err
	}
	seen := make(map[string]bool, len(allowed))
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		// Inside an object the decoder only returns string keys.
		key, _ := tok.(string)
		switch {
		case !allowed[key]:
			return &keyError{field: key, msg: "unknown field " + key}
		case seen[key]:
			return &keyError{field: key, msg: "duplicate field " + key}
		}
		seen[key] = true
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return err
		}
	}
	return nil
}

// jsonFieldNames returns the JSON names of the fields of struct T, read from
// the same tags encoding/json uses, so the DTO stays the single source.
func jsonFieldNames[T any]() map[string]bool {
	t := reflect.TypeFor[T]()
	names := make(map[string]bool, t.NumField())
	for f := range t.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		switch {
		case !f.IsExported() || name == "-":
			continue
		case name == "":
			name = f.Name
		}
		names[name] = true
	}
	return names
}

// bodyError turns a decoding error into a field error with a fixed message:
// the decoder's own text names Go types and must not reach the client.
func bodyError(err error) error {
	field, msg := "", errBodyNotObject.Error()

	var (
		tooLarge *http.MaxBytesError
		typeErr  *json.UnmarshalTypeError
		keyErr   *keyError
	)
	switch {
	case errors.As(err, &tooLarge):
		msg = errBodyTooLarge.Error()
	case errors.Is(err, errBodyNotUTF8):
		msg = errBodyNotUTF8.Error()
	case errors.As(err, &keyErr):
		field, msg = keyErr.field, keyErr.msg
	case errors.Is(err, domain.ErrInvalidMoney):
		// Money is only used by amount; its own message is generic.
		field, msg = "amount", "amount must be a JSON number without exponent and with at most 2 decimals"
	case errors.As(err, &typeErr) && typeErr.Field != "":
		// Every request field but amount (handled above) is a string.
		field, msg = typeErr.Field, typeErr.Field+" must be a string"
	}
	return &domain.ValidationError{
		Kind:   domain.ErrInvalidRequest,
		Errors: []domain.FieldError{{Code: domain.CodeInvalidRequest, Field: field, Message: msg}},
	}
}

func (h *handler) writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	writeBody(w, h.loggerFor(r.Context()), status, "application/json", v)
}

func writeBody(w http.ResponseWriter, logger *slog.Logger, status int, contentType string, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		// Only reachable through a programming error in the DTOs.
		logger.Error("encode response", "error", err)
		status, contentType, body = http.StatusInternalServerError, problemContentType, internalProblemBody
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	if _, err := w.Write(body); err != nil {
		logger.Debug("write response", "error", err)
	}
}

// loggerFor returns the base logger with the request id of ctx.
func (h *handler) loggerFor(ctx context.Context) *slog.Logger {
	return withRequestIDAttr(ctx, h.logger)
}
