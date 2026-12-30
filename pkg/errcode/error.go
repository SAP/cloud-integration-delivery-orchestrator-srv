// Package errcode defines the domain-to-HTTP error contract (APIError) and the
// minimal set of cross-cutting machine-readable error codes shared with the
// frontend error classifier (RFC 019).
package errcode

const (
	InvalidInput        = "INVALID_INPUT"
	UpstreamUnavailable = "GATEWAY_UNAVAILABLE"
	Internal            = "BACKEND_ERROR"
)

// Kind classifies a domain error into transport-agnostic failure categories
// mapped to HTTP status codes at the handler boundary.
type Kind int

const (
	KindInvalid             Kind = iota // 400 Bad Request
	KindForbidden                       // 403 Forbidden
	KindNotFound                        // 404 Not Found
	KindConflict                        // 409 Conflict
	KindUpstreamUnavailable             // 502 Bad Gateway
)

// Status describes the machine-readable error metadata carried by an APIError.
type Status struct {
	Kind    Kind
	Code    string
	Details any
}

// APIError is a narrow behavioral interface (modeled on Kubernetes APIStatus).
// Domain errors — whether lightweight sentinels or rich structs with custom
// Error() formatting and structured Details — implement APIError so HTTP
// handlers translate them via a single FailErr helper without enumerating
// concrete service error types.
type APIError interface {
	error
	APIStatus() Status
}

type domainError struct {
	kind    Kind
	code    string
	message string
}

func (e *domainError) Error() string    { return e.message }
func (e *domainError) APIStatus() Status { return Status{Kind: e.kind, Code: e.code} }

// NewInvalid creates a 400-class domain error.
func NewInvalid(code, message string) error {
	return &domainError{kind: KindInvalid, code: code, message: message}
}

// NewForbidden creates a 403-class domain error.
func NewForbidden(code, message string) error {
	return &domainError{kind: KindForbidden, code: code, message: message}
}

// NewNotFound creates a 404-class domain error.
func NewNotFound(code, message string) error {
	return &domainError{kind: KindNotFound, code: code, message: message}
}

// NewConflict creates a 409-class domain error.
func NewConflict(code, message string) error {
	return &domainError{kind: KindConflict, code: code, message: message}
}

// NewUpstreamUnavailable creates a 502-class domain error for unreachable upstream dependencies.
func NewUpstreamUnavailable(code, message string) error {
	return &domainError{kind: KindUpstreamUnavailable, code: code, message: message}
}

type detailedError struct {
	err     error
	status  Status
	message string
}

func (e *detailedError) Error() string {
	if e.message != "" {
		return e.message
	}
	return e.err.Error()
}

func (e *detailedError) Unwrap() error { return e.err }

func (e *detailedError) APIStatus() Status { return e.status }

// WithDetails wraps an APIError with structured Details (e.g. a dry-run preview
// payload) while preserving errors.Is matching on the wrapped sentinel.
func WithDetails(err error, details any) error {
	var apiErr APIError
	if err == nil {
		return nil
	}
	var st Status
	if asAPIError(err, &apiErr) {
		st = apiErr.APIStatus()
	}
	st.Details = details
	return &detailedError{err: err, status: st}
}

func asAPIError(err error, target *APIError) bool {
	for err != nil {
		if ae, ok := err.(APIError); ok {
			*target = ae
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
