package truto

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// ErrTimeout is matched (with errors.Is) by the error returned when a request
// attempt runs longer than the configured timeout.
var ErrTimeout = errors.New("truto: request timed out")

// ErrUnclearWrite is matched (with errors.Is) by the error of a write that may
// have gone through although no clear answer came back. The record may already
// exist, so look it up before you send the call again. The error keeps its
// other type too: errors.As still finds an *Error, and errors.Is still matches
// ErrTimeout.
var ErrUnclearWrite = errors.New("truto: this write may have gone through")

// The advice added to the text of an error that matches ErrUnclearWrite.
const (
	unclearWriteText      = "This write may have gone through, so the record may already exist. Check before you send it again."
	unclearKeyedWriteText = unclearWriteText + " Then use a new Idempotency-Key: the old one can return this error again for 24 hours."
)

// Done is returned by Iterator.Next when there are no more items. The name
// follows google.golang.org/api/iterator.Done, so loops read naturally.
//
//lint:ignore ST1012 Done is a loop sentinel, not a failure.
var Done = errors.New("truto: no more items")

// Error is returned when the Truto API answers with a non-2xx status.
type Error struct {
	// StatusCode is the HTTP status code, e.g. 404.
	StatusCode int
	// Status is the HTTP status text, e.g. "404 Not Found".
	Status string
	// Body is the parsed JSON body, or the body as a string when it is not JSON.
	Body any
	// RawBody is the response body as received.
	RawBody []byte
	// Header holds the response headers.
	Header http.Header
	// Method and Path identify the request that failed.
	Method string
	Path   string

	// advice is set when the write may have gone through.
	advice string
}

func (e *Error) Error() string {
	return withAdvice(e.text(), e.advice)
}

// Is makes the error of a write that may have gone through match
// ErrUnclearWrite.
func (e *Error) Is(target error) bool {
	return target == ErrUnclearWrite && e.advice != ""
}

func (e *Error) text() string {
	msg := e.Message()
	if msg == "" {
		return fmt.Sprintf("truto: %s %s: %s", e.Method, e.Path, e.Status)
	}
	return fmt.Sprintf("truto: %s %s: %s: %s", e.Method, e.Path, e.Status, msg)
}

// unclearWriteError is any other error of a write that may have gone through: a
// broken connection, a timeout, or a success answer that cannot be read.
type unclearWriteError struct {
	err    error
	advice string
}

func (e *unclearWriteError) Error() string { return withAdvice(e.err.Error(), e.advice) }

func (e *unclearWriteError) Unwrap() []error { return []error{e.err, ErrUnclearWrite} }

// withAdvice adds the advice to an error text as a new sentence.
func withAdvice(text, advice string) string {
	if advice == "" {
		return text
	}
	text = strings.TrimSpace(text)
	if !strings.HasSuffix(text, ".") && !strings.HasSuffix(text, "!") && !strings.HasSuffix(text, "?") {
		text += "."
	}
	return text + " " + advice
}

// Message returns the "message" or "error" field of a JSON error body, if any.
// Truto puts the detail in "message" and the status text in "error", as in
// {"message":"state_key is required","statusCode":400,"error":"Bad Request"}.
func (e *Error) Message() string {
	if m, ok := e.Body.(map[string]any); ok {
		for _, k := range []string{"message", "error"} {
			if s, ok := m[k].(string); ok && s != "" {
				return s
			}
		}
	}
	if s, ok := e.Body.(string); ok && len(s) <= 200 {
		return s
	}
	return ""
}

// DecodeBody decodes the JSON error body into v.
func (e *Error) DecodeBody(v any) error {
	return json.Unmarshal(e.RawBody, v)
}

// IsNotFound reports whether err is a Truto API 404.
func IsNotFound(err error) bool { return hasStatus(err, http.StatusNotFound) }

// IsUnauthorized reports whether err is a Truto API 401.
func IsUnauthorized(err error) bool { return hasStatus(err, http.StatusUnauthorized) }

// IsRateLimited reports whether err is a Truto API 429 (after retries ran out).
func IsRateLimited(err error) bool { return hasStatus(err, http.StatusTooManyRequests) }

func hasStatus(err error, code int) bool {
	var e *Error
	return errors.As(err, &e) && e.StatusCode == code
}
