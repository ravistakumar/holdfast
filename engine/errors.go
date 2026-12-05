package engine

import (
	"errors"
	"fmt"
)

// Code is a stable, machine-readable error category. Clients, including AI
// agents, should branch on the code and show the message to a human or model.
// Codes are part of the public API: new ones may be added, existing ones do
// not change meaning.
type Code string

// Error codes. The HTTP status each maps to is listed in the api package.
const (
	// CodeInvalidArgument: the request is malformed or a value is out of
	// range. Retrying unchanged will fail again.
	CodeInvalidArgument Code = "invalid_argument"
	// CodeNotFound: the addressed record does not exist.
	CodeNotFound Code = "not_found"
	// CodeAlreadyExists: a create collided with an existing record.
	CodeAlreadyExists Code = "already_exists"
	// CodeVersionConflict: a compare-and-swap write lost a race. Re-read and
	// retry.
	CodeVersionConflict Code = "version_conflict"
	// CodeFailedPrecondition: the request is valid but the system is not in
	// a state to serve it, for example an embedder mismatch.
	CodeFailedPrecondition Code = "failed_precondition"
	// CodeUnauthenticated: credentials are missing or wrong.
	CodeUnauthenticated Code = "unauthenticated"
	// CodePermissionDenied: the caller is known but not allowed to do this.
	CodePermissionDenied Code = "permission_denied"
	// CodeUnknownOperation: no operation has the requested name.
	CodeUnknownOperation Code = "unknown_operation"
	// CodePayloadTooLarge: the request or one of its values exceeds a limit.
	CodePayloadTooLarge Code = "payload_too_large"
	// CodeUnavailable: a transient failure, such as an embedding API outage
	// or a namespace that is shutting down. Retrying later may succeed.
	CodeUnavailable Code = "unavailable"
	// CodeInternal: a bug or an unexpected condition in Holdfast.
	CodeInternal Code = "internal"
)

// Error is the error type returned by every engine and API operation.
type Error struct {
	Code    Code           `json:"code" desc:"Stable machine-readable category. Branch on this."`
	Message string         `json:"message" desc:"Human-readable explanation, written to help the caller fix the request."`
	Details map[string]any `json:"details,omitempty" desc:"Structured context, such as the current version on a version_conflict."`
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Message }

// Errorf builds an Error with a formatted message.
func Errorf(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// With attaches one structured detail and returns the same error, for
// chaining.
func (e *Error) With(key string, value any) *Error {
	if e.Details == nil {
		e.Details = make(map[string]any)
	}
	e.Details[key] = value
	return e
}

// AsError converts any error to an *Error. Errors that did not originate in
// Holdfast are reported as CodeInternal. A nil error yields nil.
func AsError(err error) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Code: CodeInternal, Message: err.Error()}
}

// CodeOf returns the code of err, or the empty string for a nil error.
func CodeOf(err error) Code {
	if err == nil {
		return ""
	}
	return AsError(err).Code
}
