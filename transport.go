package truto

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"time"
)

// request describes one API call before options are applied.
type request struct {
	method string
	path   string // without leading slash, already escaped
	body   any    // JSON-encoded when non-nil
	// read marks a call that changes nothing although it is not a GET.
	read bool
	// noRecord marks a call that makes no record, such as a test event.
	noRecord bool
}

// response is a successful (2xx) response.
type response struct {
	statusCode  int
	contentType string
	body        []byte
	// advice is what an error about this answer must say about the write.
	advice string
}

func (r *response) isJSON() bool { return strings.Contains(r.contentType, "json") }

// decodeInto decodes a JSON response into out. Empty and 204 responses leave
// out untouched.
func (r *response) decodeInto(out any) error {
	if out == nil || r.statusCode == http.StatusNoContent || len(bytes.TrimSpace(r.body)) == 0 {
		return nil
	}
	if !r.isJSON() {
		return markUnclear(fmt.Errorf("truto: expected a JSON response, got %q", r.contentType), r.advice)
	}
	if err := json.Unmarshal(r.body, out); err != nil {
		return markUnclear(fmt.Errorf("truto: decoding response: %w", err), r.advice)
	}
	return nil
}

func (c *Client) settingsFor(opts []Option) settings {
	s := c.settings.clone()
	for _, o := range opts {
		o(&s)
	}
	return s
}

// do sends a request with retries and returns the 2xx response.
func (c *Client) do(ctx context.Context, req request, opts []Option) (*response, error) {
	s := c.settingsFor(opts)

	url := s.baseURL + "/" + req.path
	qs, err := encodeQuery(s.query)
	if err != nil {
		return nil, fmt.Errorf("truto: encoding query: %w", err)
	}
	if qs != "" {
		url += "?" + qs
	}

	var payload []byte
	if req.body != nil {
		payload, err = json.Marshal(req.body)
		if err != nil {
			return nil, fmt.Errorf("truto: encoding body: %w", err)
		}
	}

	rules := rulesFor(req, s)
	maxRetries := s.maxRetries
	if s.noRetry {
		maxRetries = 0
	}

	// unclear: this attempt or an earlier one may have made the record. A later
	// clear answer does not take that back.
	unclear := false
	for attempt := 0; ; attempt++ {
		resp, body, fail, err := c.attempt(ctx, s, rules, req.method, url, payload)
		if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			// An answer nobody can read leaves a write as unclear as no answer.
			unclear = unclear || rules.mayHaveWritten(failure{})
			return &response{
				statusCode:  resp.StatusCode,
				contentType: resp.Header.Get("Content-Type"),
				body:        body,
				advice:      rules.advice(unclear),
			}, nil
		}
		if err != nil && ctx.Err() != nil {
			// The caller stopped the call: its own error, unchanged.
			return nil, err
		}
		var apiErr *Error
		if err == nil {
			apiErr = newAPIError(req, resp, body)
			fail = failure{status: resp.StatusCode, marked: saysUnclear(apiErr.Body)}
		}
		unclear = unclear || rules.mayHaveWritten(fail)

		if attempt >= maxRetries || !rules.repeats(fail) {
			if apiErr != nil {
				apiErr.advice = rules.advice(unclear)
				return nil, apiErr
			}
			return nil, markUnclear(err, rules.advice(unclear))
		}

		var wait time.Duration
		switch fail.status {
		case http.StatusTooManyRequests:
			wait = retryAfter(resp.Header, s.defaultRetryAfter)
			if s.onRateLimited != nil {
				s.onRateLimited(RateLimitInfo{RetryAfter: wait, RetryCount: attempt})
			}
		case http.StatusTooEarly:
			wait = retryAfter(resp.Header, backoff(attempt))
		default:
			wait = backoff(attempt)
		}
		if s.onRetry != nil {
			s.onRetry(RetryInfo{RetryCount: attempt + 1, StatusCode: fail.status, Wait: wait})
		}
		if err := sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// attempt sends one HTTP request. When it returns an error there is no whole
// answer, and the failure says what is known about the request. An error answer
// whose body breaks off is still an answer: its status counts, and the body is
// what arrived.
func (c *Client) attempt(ctx context.Context, s settings, rules callRules, method, url string, payload []byte) (*http.Response, []byte, failure, error) {
	var trace connTrace
	actx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(string) { trace.asked.Store(true) },
		GotConn: func(httptrace.GotConnInfo) { trace.got.Store(true) },
	})
	cancel := func() {}
	if s.timeout > 0 {
		actx, cancel = context.WithTimeout(actx, s.timeout)
	}
	defer cancel()

	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	hreq, err := http.NewRequestWithContext(actx, method, url, body)
	if err != nil {
		return nil, nil, failure{refused: true}, fmt.Errorf("truto: building request: %w", err)
	}
	for k, vs := range s.headers {
		for _, v := range vs {
			hreq.Header.Add(k, v)
		}
	}
	hreq.Header.Set("Authorization", "Bearer "+c.token)
	if hreq.Header.Get("Accept") == "" {
		hreq.Header.Set("Accept", "application/json")
	}
	hreq.Header.Set("User-Agent", userAgent)
	if payload != nil && hreq.Header.Get("Content-Type") == "" {
		hreq.Header.Set("Content-Type", "application/json")
	}
	if !rules.read {
		stopReplay(hreq.Header)
	}

	resp, err := s.httpClient.Do(hreq)
	if err == nil {
		var data []byte
		data, err = io.ReadAll(resp.Body)
		resp.Body.Close()
		success := resp.StatusCode >= 200 && resp.StatusCode < 300
		if err == nil || (!success && ctx.Err() == nil) {
			return resp, data, failure{}, nil
		}
	}
	if ctx.Err() != nil {
		return nil, nil, failure{}, ctx.Err()
	}
	fail := networkFailure(err, s.httpClient, &trace)
	if errors.Is(err, context.DeadlineExceeded) {
		fail.final = true
		return nil, nil, fail, fmt.Errorf("%w: %s %s after %s", ErrTimeout, method, url, s.timeout)
	}
	return nil, nil, fail, fmt.Errorf("truto: %s %s: %w", method, url, err)
}

// saysUnclear reports whether an error body itself says that the write may have
// gone through.
func saysUnclear(body any) bool {
	m, ok := body.(map[string]any)
	return ok && m["truto_write_result"] == "unclear"
}

// markUnclear makes err match ErrUnclearWrite when there is advice to give.
func markUnclear(err error, advice string) error {
	if advice == "" {
		return err
	}
	return &unclearWriteError{err: err, advice: advice}
}

func newAPIError(req request, resp *http.Response, body []byte) *Error {
	e := &Error{
		StatusCode: resp.StatusCode,
		Status:     resp.Status,
		RawBody:    body,
		Header:     resp.Header,
		Method:     req.method,
		Path:       "/" + req.path,
	}
	var parsed any
	if strings.Contains(resp.Header.Get("Content-Type"), "json") && json.Unmarshal(body, &parsed) == nil {
		e.Body = parsed
	} else if len(body) > 0 {
		e.Body = string(body)
	}
	return e
}

// retryAfter reads a Retry-After header given in seconds.
func retryAfter(h http.Header, fallback time.Duration) time.Duration {
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if secs, err := strconv.ParseFloat(v, 64); err == nil && secs > 0 {
			return time.Duration(secs * float64(time.Second))
		}
		if t, err := http.ParseTime(v); err == nil {
			if d := time.Until(t); d > 0 {
				return d
			}
		}
	}
	return fallback
}

// backoff returns an exponential backoff with full jitter for the given attempt.
func backoff(attempt int) time.Duration {
	ceiling := backoffBase << min(attempt, 10)
	if ceiling > backoffCap || ceiling <= 0 {
		ceiling = backoffCap
	}
	return time.Duration(rand.Int64N(int64(ceiling) + 1))
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Typed helpers used by the resource services.

func getJSON[T any](ctx context.Context, c *Client, path string, opts []Option) (*T, error) {
	return sendJSON[T](ctx, c, http.MethodGet, path, nil, opts)
}

func sendJSON[T any](ctx context.Context, c *Client, method, path string, body any, opts []Option) (*T, error) {
	return sendRequest[T](ctx, c, request{method: method, path: path, body: body}, opts)
}

func sendRequest[T any](ctx context.Context, c *Client, req request, opts []Option) (*T, error) {
	resp, err := c.do(ctx, req, opts)
	if err != nil {
		return nil, err
	}
	out := new(T)
	if err := resp.decodeInto(out); err != nil {
		return nil, err
	}
	return out, nil
}

func sendRaw(ctx context.Context, c *Client, method, path string, body any, opts []Option) (*RawResponse, error) {
	resp, err := c.do(ctx, request{method: method, path: path, body: body}, opts)
	if err != nil {
		return nil, err
	}
	return &RawResponse{StatusCode: resp.statusCode, ContentType: resp.contentType, Body: resp.body}, nil
}
