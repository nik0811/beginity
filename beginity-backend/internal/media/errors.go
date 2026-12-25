package media

import "fmt"

// Error kinds mirror the clients' AppFailureKind so both apps can map them
// without a translation table: validation, unauthorized, forbidden, notFound,
// conflict, rateLimited, server.
type Error struct {
	Kind        string            `json:"kind"`
	Message     string            `json:"message"`
	FieldErrors map[string]string `json:"fieldErrors,omitempty"`
	RetryAfter  int               `json:"retryAfterSeconds,omitempty"`
	Detail      any               `json:"detail,omitempty"`
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Kind, e.Message) }

func errValidation(field, msg string) *Error {
	return &Error{Kind: "validation", Message: msg, FieldErrors: map[string]string{field: msg}}
}

var (
	errUnauthorized = &Error{Kind: "unauthorized", Message: "Sign in again to continue."}
	// Not-found and forbidden are deliberately indistinguishable for objects the
	// caller does not own, so ids cannot be probed (BOLA/IDOR enumeration).
	errNotFound = &Error{Kind: "notFound", Message: "That upload or media item was not found."}
)

func errConflict(msg string, detail any) *Error {
	return &Error{Kind: "conflict", Message: msg, Detail: detail}
}

func errRateLimited(seconds int) *Error {
	return &Error{Kind: "rateLimited", Message: "Too many requests. Try again shortly.", RetryAfter: seconds}
}
