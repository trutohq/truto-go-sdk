package truto

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
)

// When a failed call is sent again.
//
// A read is safe to send twice. A write is not: after a 502 or a broken
// connection nobody knows whether the app made the record, and a second send
// can make it twice. So after such an answer a write goes out again only when
// the caller says that a second send does no harm (WithSafeToRetry). An
// Idempotency-Key alone is not enough: a repeat can arrive while the first
// call still runs, and then it runs too.
//
// A 429 or 425 usually turns a call away at the start, so a write is repeated
// after one. The limit: a call that makes several requests to the app can get
// a 429 for a later request, after an earlier one already wrote. Truto's
// answer does not say so yet, so the whole call is repeated. WithNoRetry
// avoids that. An answer that does say so (truto_write_result: "unclear")
// counts as unclear, whatever its status.

// callRules says how one call may be repeated.
type callRules struct {
	// read: the call changes nothing, or the caller said a repeat is safe.
	read bool
	// safeToRetry: the caller said that a second send does no harm.
	safeToRetry bool
	// keyed: a write whose answer Truto keeps under its Idempotency-Key.
	keyed bool
	// noRecord: the call makes no record, so its error gets no warning.
	noRecord bool
	// codes are the statuses that are sent again when the call may be.
	codes []int
}

// failure is how one attempt failed.
type failure struct {
	// status is 0 when no whole answer came back.
	status int
	// marked: Truto's answer itself says that the write is unclear.
	marked bool
	// final: never sent again, because it ran past its time limit.
	final bool
	// refused: net/http refused the request itself, so it never left and a
	// second send would be refused too.
	refused bool
	// noConnection: no connection was ready for use, so nothing was sent.
	noConnection bool
}

func rulesFor(req request, s settings) callRules {
	method := strings.ToUpper(req.method)
	r := callRules{
		read:     req.read || method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions,
		keyed:    !req.read && s.headers.Get("Idempotency-Key") != "" && honoursKey(method, req.path),
		noRecord: req.noRecord,
		codes:    append(slices.Clone(baseRetryStatusCodes), s.retryStatusCodes...),
	}
	if s.safeToRetry != nil {
		r.read = *s.safeToRetry
		r.safeToRetry = *s.safeToRetry
	}
	return r
}

// honoursKey reports whether Truto reads the Idempotency-Key of a call. It
// ignores the header on every other call.
func honoursKey(method, path string) bool {
	path, _, _ = strings.Cut(path, "?")
	switch method {
	case http.MethodPost:
		return strings.HasPrefix(path, "unified/") || strings.HasPrefix(path, "proxy/") || path == "batch-request"
	case http.MethodPatch:
		return strings.HasPrefix(path, "unified/") || strings.HasPrefix(path, "proxy/")
	}
	return false
}

// isReadMethod reports whether a unified or Proxy API method only reads,
// although it is sent as a POST.
func isReadMethod(method string) bool {
	return method == "list" || method == "get" || method == "download"
}

// unclear reports whether the failure leaves open what the call did.
func (f failure) unclear() bool {
	if f.refused || f.noConnection {
		return false
	}
	return f.status == 0 || f.status == http.StatusRequestTimeout || f.status >= 500 || f.marked
}

// mayHaveWritten reports whether the failed attempt may have made or changed a
// record.
func (r callRules) mayHaveWritten(f failure) bool {
	// WithSafeToRetry(true) makes a write repeat like a read. One with a key
	// is still a write, and its next send needs a new key.
	write := !r.read || (r.safeToRetry && r.keyed)
	return f.unclear() && (write || f.marked)
}

// repeats reports whether the call may be sent again after the failure.
func (r callRules) repeats(f failure) bool {
	if f.final || f.refused {
		return false
	}
	if f.status != 0 && !slices.Contains(r.codes, f.status) {
		return false
	}
	return !f.unclear() || r.safeToRetry || (r.read && !f.marked)
}

// advice returns what the final error must say, given whether any attempt may
// have made the record.
func (r callRules) advice(unclear bool) string {
	switch {
	case !unclear || r.noRecord:
		return ""
	case r.keyed:
		return unclearKeyedWriteText
	}
	return unclearWriteText
}

// stopReplay keeps net/http from sending a write again by itself. When a
// reused connection breaks, its transport repeats any request whose header map
// has one of these two exact names. It looks for this spelling only, header
// names have no case on the wire, and it still repeats a request of which
// nothing was written yet.
func stopReplay(h http.Header) {
	for _, name := range []string{"Idempotency-Key", "X-Idempotency-Key"} {
		if values, ok := h[name]; ok {
			delete(h, name)
			h[strings.ToLower(name)] = values
		}
	}
}

// refusedErrors start the errors net/http returns for a request it does not
// send. It has no type for them. A text that changes in a later Go version
// makes a write say too much, never too little.
var refusedErrors = []string{
	"net/http: invalid header field name",
	"net/http: invalid header field value",
	"net/http: invalid method",
	"unsupported protocol scheme",
	"http: no Host in request URL",
}

// connTrace is what net/http reported about the connection of one request.
type connTrace struct {
	// asked: Go's own transport looked for a connection. It does not report
	// this for a protocol that the caller registered on it.
	asked atomic.Bool
	// got: a connection was handed to the request at least once.
	got atomic.Bool
}

// neverConnected reports whether the request got no connection for certain.
// Only Go's own transport is trusted to report each connection.
func (t *connTrace) neverConnected(c *http.Client) bool {
	_, own := c.Transport.(*http.Transport)
	return (own || c.Transport == nil) && t.asked.Load() && !t.got.Load()
}

// networkFailure sorts the error of a request that got no answer. A custom
// client may repeat by itself, so its last error alone does not show that
// nothing left.
func networkFailure(err error, c *http.Client, trace *connTrace) failure {
	if trace.got.Load() {
		return failure{}
	}
	var op *net.OpError
	if errors.As(err, &op) && (op.Op == "dial" || op.Op == "proxyconnect") {
		return failure{noConnection: true}
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		for _, text := range refusedErrors {
			if strings.HasPrefix(ue.Err.Error(), text) {
				return failure{refused: true}
			}
		}
	}
	// A failed TLS handshake or a connect that ran out of time has other types.
	return failure{noConnection: trace.neverConnected(c)}
}
