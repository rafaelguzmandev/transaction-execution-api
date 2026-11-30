package domain

import (
	"errors"
	"strings"
)

// ErrInvalidRequest classifies a ValidationError as a format error (HTTP 400).
var ErrInvalidRequest = errors.New("invalid request")

// ErrBusinessRule classifies a ValidationError as a business-rule violation (HTTP 422).
var ErrBusinessRule = errors.New("business rule violation")

// CodeInvalidRequest is the FieldError code of every format error.
const CodeInvalidRequest = "INVALID_REQUEST"

// FieldError describes one invalid field of a request.
type FieldError struct {
	Code    string
	Field   string
	Message string
}

// ValidationError carries every problem found in a request; Kind is what
// errors.Is matches.
type ValidationError struct {
	Kind   error
	Errors []FieldError
}

func (e *ValidationError) Error() string {
	parts := make([]string, 0, len(e.Errors))
	for _, fe := range e.Errors {
		parts = append(parts, fe.Field+": "+fe.Message)
	}
	return e.Kind.Error() + ": " + strings.Join(parts, "; ")
}

// Unwrap returns Kind.
func (e *ValidationError) Unwrap() error { return e.Kind }
