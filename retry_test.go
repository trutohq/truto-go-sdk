package truto_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	truto "github.com/trutohq/truto-go-sdk"
)

const (
	mayExist   = "This write may have gone through, so the record may already exist. Check before you send it again."
	useNewKey  = "Then use a new Idempotency-Key: the old one can return this error again for 24 hours."
	brokenConn = 0 // in place of a status: hang up without an answer
)

var (
	contacts = truto.UnifiedResource{Model: "crm", Resource: "contacts", IntegratedAccountID: "ia_1"}
	deals    = truto.ProxyResource{Resource: "deals", IntegratedAccountID: "ia_1"}
	key      = truto.WithHeader("Idempotency-Key", "k1")
	oneRetry = truto.WithMaxRetries(1)
)

// call is one SDK call under test.
type call struct {
	name string
	do   func(c *truto.Client, opts ...truto.Option) error
}

func errOnly[T any](_ T, err error) error { return err }

var create = call{"unified create", func(c *truto.Client, o ...truto.Option) error {
	return errOnly(c.Unified.Create(ctx, contacts, truto.Record{"name": "x"}, o...))
}}

var get = call{"unified get", func(c *truto.Client, o ...truto.Option) error {
	return errOnly(c.Unified.Get(ctx, contacts, "1", o...))
}}

var writes = []call{
	create,
	{"tenant create", func(c *truto.Client, o ...truto.Option) error {
		return errOnly(c.Tenants.Create(ctx, truto.TenantCreateRequest{ID: "t1"}, o...))
	}},
	{"unified update", func(c *truto.Client, o ...truto.Option) error {
		return errOnly(c.Unified.Update(ctx, contacts, "1", truto.Record{}, o...))
	}},
	{"unified delete", func(c *truto.Client, o ...truto.Option) error {
		return errOnly(c.Unified.Delete(ctx, contacts, "1", o...))
	}},
	{"unified custom method", func(c *truto.Client, o ...truto.Option) error {
		return errOnly(c.Unified.CustomMethod(ctx, contacts, "merge", nil, o...))
	}},
	{"proxy create", func(c *truto.Client, o ...truto.Option) error {
		return errOnly(c.Proxy.Create(ctx, deals, truto.Record{}, o...))
	}},
	{"proxy custom method", func(c *truto.Client, o ...truto.Option) error {
		return errOnly(c.Proxy.CustomMethod(ctx, deals, "close", nil, o...))
	}},
	{"custom post", func(c *truto.Client, o ...truto.Option) error {
		return errOnly(c.Custom.Post(ctx, "ia_1", "orders", truto.Record{}, o...))
	}},
	{"custom put", func(c *truto.Client, o ...truto.Option) error {
		return errOnly(c.Custom.Put(ctx, "ia_1", "orders/1", truto.Record{}, o...))
	}},
	{"mcp tools/call", func(c *truto.Client, o ...truto.Option) error {
		return errOnly(c.MCP.CallTool(ctx, "tok", "create_contact", nil, o...))
	}},
	{"batch request", func(c *truto.Client, o ...truto.Option) error {
		return errOnly(c.BatchRequests.Create(ctx, truto.BatchRequestSchema{}, o...))
	}},
	{"Client.Do post", func(c *truto.Client, o ...truto.Option) error {
		return c.Do(ctx, "POST", "/unified/crm/contacts/list", nil, nil, o...)
	}},
}

var reads = []call{
	get,
	{"tenant list", func(c *truto.Client, o ...truto.Option) error { return errOnly(c.Tenants.List(ctx, o...).All()) }},
	{"unified custom method list", func(c *truto.Client, o ...truto.Option) error {
		return errOnly(c.Unified.CustomMethod(ctx, contacts, "list", nil, o...))
	}},
	{"proxy custom method download", func(c *truto.Client, o ...truto.Option) error {
		return errOnly(c.Proxy.CustomMethod(ctx, deals, "download", nil, o...))
	}},
	{"mcp initialize", func(c *truto.Client, o ...truto.Option) error {
		return errOnly(c.MCP.Initialize(ctx, "tok", "n", "1", o...))
	}},
	{"mcp tools/list", func(c *truto.Client, o ...truto.Option) error { return errOnly(c.MCP.ListTools(ctx, "tok", o...)) }},
	{"Client.Do lower-case get", func(c *truto.Client, o ...truto.Option) error {
		return c.Do(ctx, "get", "/unified/crm/contacts", nil, nil, o...)
	}},
}

func hangUp(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		conn.Close()
	}
}

// answers makes a server that gives these answers in turn, and success after
// the last one.
func answers(t *testing.T, statuses ...int) (*mock, *truto.Client) {
	t.Helper()
	return newMock(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		switch {
		case n >= len(statuses):
			writeJSON(w, 200, map[string]any{"id": "1"})
		case statuses[n] == brokenConn:
			hangUp(w)
		default:
			if statuses[n] == 429 || statuses[n] == 425 {
				w.Header().Set("Retry-After", "0.02")
			}
			writeJSON(w, statuses[n], map[string]any{"message": "answer " + fmt.Sprint(statuses[n])})
		}
	})
}

func wantCalls(t *testing.T, m *mock, want int) {
	t.Helper()
	if got := len(m.calls()); got != want {
		t.Errorf("the server got %d calls, want %d", got, want)
	}
}

func wantUnclear(t *testing.T, err error, keyed bool) {
	t.Helper()
	if err == nil {
		t.Fatal("want an error")
	}
	want := mayExist
	if keyed {
		want += " " + useNewKey
	}
	if !errors.Is(err, truto.ErrUnclearWrite) || !strings.HasSuffix(err.Error(), ". "+want) {
		t.Errorf("want an error that ends in %q and matches ErrUnclearWrite, got %q", want, err)
	}
	if !keyed && strings.Contains(err.Error(), useNewKey) {
		t.Errorf("a call without a key must not speak of one: %q", err)
	}
}

func wantClear(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("want an error")
	}
	if errors.Is(err, truto.ErrUnclearWrite) || strings.Contains(err.Error(), "may already exist") {
		t.Errorf("the error must not say that the record may exist: %q", err)
	}
}

func name(status int) string {
	if status == brokenConn {
		return "broken connection"
	}
	return fmt.Sprint(status)
}

func TestWriteGoesOutOnceAfterAnUnclearAnswer(t *testing.T) {
	for _, w := range writes {
		for _, status := range []int{408, 502, 503, 504, brokenConn} {
			t.Run(w.name+"/"+name(status), func(t *testing.T) {
				t.Parallel()
				m, c := answers(t, status)
				err := w.do(c, oneRetry)
				wantUnclear(t, err, false)
				wantCalls(t, m, 1)
				var apiErr *truto.Error
				if status != brokenConn && (!errors.As(err, &apiErr) || apiErr.StatusCode != status || apiErr.Message() != "answer "+name(status)) {
					t.Errorf("the API error is lost: %v", err)
				}
			})
		}
	}
}

func TestReadIsRepeatedAfterAnUnclearAnswer(t *testing.T) {
	for _, r := range reads {
		for _, status := range []int{408, 502, 503, 504, brokenConn} {
			t.Run(r.name+"/"+name(status), func(t *testing.T) {
				t.Parallel()
				m, c := answers(t, status)
				// A server that hangs up on a new connection: net/http does not
				// repeat that by itself, so the second call is the client's.
				if err := r.do(c, oneRetry); err != nil {
					t.Fatal(err)
				}
				wantCalls(t, m, 2)
			})
		}
	}
}

func TestEveryCallIsRepeatedAfter409And425And429(t *testing.T) {
	for _, k := range append(append([]call{}, writes...), reads...) {
		for _, status := range []int{409, 425, 429} {
			t.Run(k.name+"/"+name(status), func(t *testing.T) {
				t.Parallel()
				m, c := answers(t, status)
				if err := k.do(c, oneRetry); err != nil {
					t.Fatal(err)
				}
				wantCalls(t, m, 2)
			})
		}
	}
}

func TestWriteThatRunsOutOfTriesAfterA429IsClear(t *testing.T) {
	m, c := answers(t, 429, 429)
	wantClear(t, create.do(c, oneRetry))
	wantCalls(t, m, 2)
}

// The wait after a 425 and a 429 comes from the header.
func TestWaitFollowsRetryAfter(t *testing.T) {
	for _, status := range []int{425, 429} {
		_, c := answers(t, status)
		var waits []time.Duration
		if err := create.do(c, truto.WithOnRetry(func(i truto.RetryInfo) { waits = append(waits, i.Wait) })); err != nil {
			t.Fatal(err)
		}
		if len(waits) != 1 || waits[0] != 20*time.Millisecond {
			t.Errorf("%d: waits %v", status, waits)
		}
	}
}

func TestIdempotencyKeyDoesNotRepeatAWrite(t *testing.T) {
	for _, status := range []int{408, 502, 503, 504, brokenConn} {
		m, c := answers(t, status)
		wantUnclear(t, create.do(c, key), true)
		wantCalls(t, m, 1)
	}
	// Truto ignores the key on these, so the error must not speak of it.
	for _, w := range writes {
		if w.name == "tenant create" || w.name == "unified delete" || w.name == "custom post" {
			m, c := answers(t, 502)
			wantUnclear(t, w.do(c, key), false)
			wantCalls(t, m, 1)
		}
	}
}

// net/http repeats some requests by itself when a reused connection breaks,
// and a key header in its usual spelling makes a POST one of them.
func TestKeyedWriteGoesOutOnceOnAReusedConnection(t *testing.T) {
	for _, header := range []string{"Idempotency-Key", "X-Idempotency-Key"} {
		for _, place := range []string{"call", "client"} {
			t.Run(header+"/"+place, func(t *testing.T) {
				m, c := newMock(t, func(w http.ResponseWriter, r *http.Request, n int) {
					if n == 0 {
						writeJSON(w, 200, map[string]any{})
						return
					}
					hangUp(w)
				})
				opts := []truto.Option{truto.WithHeader(header, "k1")}
				if place == "client" {
					c = truto.NewClient("test-token", append(opts, truto.WithBaseURL(m.srv.URL))...)
					opts = nil
				}
				if _, err := c.Ping(ctx); err != nil {
					t.Fatal(err)
				}
				reused := false
				tctx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
					GotConn: func(i httptrace.GotConnInfo) { reused = reused || i.Reused },
				})
				_, err := c.Unified.Create(tctx, contacts, truto.Record{"name": "x"}, opts...)
				wantUnclear(t, err, header == "Idempotency-Key")
				if !reused {
					t.Fatal("the connection was not reused, so this proves nothing")
				}
				wantCalls(t, m, 2) // the ping and one create
				if got := m.calls()[1].Header.Get(header); got != "k1" {
					t.Errorf("the server got key %q", got)
				}
			})
		}
	}
}

func TestSafeToRetry(t *testing.T) {
	t.Run("true repeats a write", func(t *testing.T) {
		t.Parallel()
		m, c := answers(t, 502)
		if err := create.do(c, oneRetry, truto.WithSafeToRetry(true)); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, m, 2)
	})
	t.Run("true on the client, false on the call", func(t *testing.T) {
		t.Parallel()
		m, _ := answers(t, 502, 502)
		c := truto.NewClient("t", truto.WithBaseURL(m.srv.URL), oneRetry, truto.WithSafeToRetry(true))
		wantUnclear(t, create.do(c, truto.WithSafeToRetry(false)), false)
		wantCalls(t, m, 1)
		if err := create.do(c); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, m, 3)
	})
	t.Run("false treats a read as a write", func(t *testing.T) {
		t.Parallel()
		m, c := answers(t, 502)
		wantUnclear(t, get.do(c, truto.WithSafeToRetry(false)), false)
		wantCalls(t, m, 1)
	})
	t.Run("true without a key gives no warning", func(t *testing.T) {
		t.Parallel()
		m, c := answers(t, 502, 502)
		wantClear(t, create.do(c, oneRetry, truto.WithSafeToRetry(true)))
		wantCalls(t, m, 2)
	})
	t.Run("true with a key still warns", func(t *testing.T) {
		t.Parallel()
		m, c := answers(t, 502, 502)
		wantUnclear(t, create.do(c, oneRetry, key, truto.WithSafeToRetry(true)), true)
		wantCalls(t, m, 2)
	})
	t.Run("no retry wins", func(t *testing.T) {
		t.Parallel()
		m, c := answers(t, 429)
		wantClear(t, create.do(c, truto.WithNoRetry(), truto.WithSafeToRetry(true)))
		wantCalls(t, m, 1)
	})
}

// A clear answer to the second attempt says nothing about the first one.
func TestUnclearIsRememberedAcrossAttempts(t *testing.T) {
	t.Run("502 then 400", func(t *testing.T) {
		m, c := answers(t, 502, 400)
		err := create.do(c, oneRetry, key, truto.WithSafeToRetry(true))
		wantUnclear(t, err, true)
		wantCalls(t, m, 2)
		var apiErr *truto.Error
		if !errors.As(err, &apiErr) || apiErr.StatusCode != 400 {
			t.Errorf("want the last answer, got %v", err)
		}
	})
	t.Run("502 then refused connection", func(t *testing.T) {
		m, c := answers(t, 502)
		closed := truto.WithOnRetry(func(truto.RetryInfo) {
			m.srv.CloseClientConnections()
			m.srv.Listener.Close()
		})
		err := create.do(c, oneRetry, key, closed, truto.WithSafeToRetry(true))
		wantUnclear(t, err, true)
		wantCalls(t, m, 1)
		var op *net.OpError
		if !errors.As(err, &op) || op.Op != "dial" {
			t.Errorf("want the refused connection, got %v", err)
		}
	})
}

// Truto can say in the body that a write is unclear. That holds for any status
// and for a read too.
func TestMarkedAnswer(t *testing.T) {
	marked := func(status int) (*mock, *truto.Client) {
		return newMock(t, func(w http.ResponseWriter, _ *http.Request, n int) {
			if n > 0 {
				writeJSON(w, 200, map[string]any{})
				return
			}
			w.Header().Set("Retry-After", "0.01")
			writeJSON(w, status, map[string]any{"message": "stopped half way", "truto_write_result": "unclear"})
		})
	}
	for _, status := range []int{400, 429, 503} {
		for _, k := range []call{create, get} {
			m, c := marked(status)
			wantUnclear(t, k.do(c), false)
			wantCalls(t, m, 1)
		}
	}
	m, c := marked(429)
	if err := create.do(c, truto.WithSafeToRetry(true)); err != nil {
		t.Fatal(err)
	}
	wantCalls(t, m, 2)
}

func TestAddedStatusCode(t *testing.T) {
	added := truto.WithRetryStatusCodes(500, 423)
	m, c := answers(t, 500)
	wantUnclear(t, create.do(c, oneRetry, added), false)
	wantCalls(t, m, 1)
	m, c = answers(t, 500)
	if err := get.do(c, oneRetry, added); err != nil {
		t.Fatal(err)
	}
	wantCalls(t, m, 2)
	m, c = answers(t, 423)
	if err := create.do(c, oneRetry, added); err != nil {
		t.Fatal(err)
	}
	wantCalls(t, m, 2)
	// Not repeated at all by default, but a write is as unclear.
	m, c = answers(t, 500)
	wantUnclear(t, create.do(c), false)
	wantCalls(t, m, 1)
}

// When no connection was made nothing was sent, so a write is repeated too.
func TestRefusedConnectionIsRepeatedWithoutAWarning(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := truto.NewClient("t", truto.WithBaseURL("http://"+l.Addr().String()))
	l.Close()
	for _, k := range []call{create, get} {
		retries := 0
		wantClear(t, k.do(c, oneRetry, truto.WithOnRetry(func(truto.RetryInfo) { retries++ })))
		if retries != 1 {
			t.Errorf("%s: %d retries, want 1", k.name, retries)
		}
	}
}

// A connection that fails before it is ready carried no request either.
func TestFailedTLSHandshakeIsRepeatedWithoutAWarning(t *testing.T) {
	var sent atomic.Int32
	untrusted := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sent.Add(1) }))
	untrusted.Config.ErrorLog = log.New(io.Discard, "", 0)
	untrusted.StartTLS()
	defer untrusted.Close()

	for what, url := range map[string]string{
		"untrusted certificate":        untrusted.URL,
		"hang-up during the handshake": "https://" + rawServer(t, func(c net.Conn) { c.Close() }),
	} {
		c := truto.NewClient("t", truto.WithBaseURL(url))
		for _, k := range []call{create, get} {
			retries := 0
			wantClear(t, k.do(c, oneRetry, truto.WithOnRetry(func(truto.RetryInfo) { retries++ })))
			if retries != 1 {
				t.Errorf("%s, %s: %d retries, want 1", what, k.name, retries)
			}
		}
	}
	if n := sent.Load(); n != 0 {
		t.Errorf("the server got %d requests, want 0", n)
	}
}

// Out of time before the connection was ready: final, but nothing was sent.
func TestTimeoutWhileConnectingGivesNoWarning(t *testing.T) {
	addr := rawServer(t, func(net.Conn) {}) // never answers the handshake
	c := truto.NewClient("t", truto.WithBaseURL("https://"+addr), truto.WithTimeout(100*time.Millisecond))
	retries := 0
	err := create.do(c, truto.WithOnRetry(func(truto.RetryInfo) { retries++ }))
	wantClear(t, err)
	if !errors.Is(err, truto.ErrTimeout) || retries != 0 {
		t.Errorf("want ErrTimeout and no retries, got %v and %d", err, retries)
	}
}

// Over HTTP/2 a connection is reported in another place of net/http.
func TestBrokenHTTP2AnswerIsUnclear(t *testing.T) {
	var sent atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("want HTTP/2, got %s", r.Proto)
		}
		sent.Add(1)
		panic(http.ErrAbortHandler)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	c := truto.NewClient("t", truto.WithBaseURL(srv.URL), truto.WithHTTPClient(srv.Client()))
	for want := int32(1); want <= 2; want++ { // a new connection, then a reused one
		wantUnclear(t, create.do(c), false)
		if n := sent.Load(); n != want {
			t.Errorf("the server got %d requests, want %d", n, want)
		}
	}
}

// rawServer accepts connections and hands each to serve. It returns its
// address.
func rawServer(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { conn.Close() })
			serve(conn)
		}
	}()
	return l.Addr().String()
}

// net/http refuses these itself. Nothing leaves, and a repeat cannot help.
func TestRequestThatCannotBeSent(t *testing.T) {
	m, _ := answers(t)
	at := truto.WithBaseURL(m.srv.URL)
	for what, c := range map[string]*truto.Client{
		"token":        truto.NewClient("t\n", at),
		"header value": truto.NewClient("t", at, truto.WithHeader("X-A", "a\nb")),
		"header name":  truto.NewClient("t", at, truto.WithHeader("X A", "a")),
		"scheme":       truto.NewClient("t", truto.WithBaseURL("ftp://127.0.0.1")),
		"no host":      truto.NewClient("t", truto.WithBaseURL("http://")),
		"address":      truto.NewClient("t", truto.WithBaseURL("http://a b")),
	} {
		for _, k := range []call{create, get} {
			retries := 0
			err := k.do(c, truto.WithOnRetry(func(truto.RetryInfo) { retries++ }))
			wantClear(t, err)
			if retries != 0 {
				t.Errorf("%s, %s: %d retries of %v", what, k.name, retries, err)
			}
		}
	}
	wantCalls(t, m, 0)
}

// cut answers with a status and half of the promised body.
func cut(t *testing.T, status int) (*mock, *truto.Client) {
	return newMock(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n > 0 {
			writeJSON(w, 200, map[string]any{})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "100")
		w.Header().Set("Retry-After", "0.02")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"message":`))
		w.(http.Flusher).Flush()
		hangUp(w)
	})
}

func TestAnswerWhoseBodyBreaksOff(t *testing.T) {
	m, c := cut(t, 429)
	var waits []time.Duration
	if err := create.do(c, truto.WithOnRetry(func(i truto.RetryInfo) { waits = append(waits, i.Wait) })); err != nil {
		t.Fatal(err)
	}
	wantCalls(t, m, 2)
	if len(waits) != 1 || waits[0] != 20*time.Millisecond {
		t.Errorf("waits %v, want the one from Retry-After", waits)
	}

	m, c = cut(t, 400)
	err := create.do(c)
	wantClear(t, err)
	wantCalls(t, m, 1)
	var apiErr *truto.Error
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 400 {
		t.Errorf("the status is lost: %v", err)
	}

	m, c = cut(t, 200)
	wantUnclear(t, create.do(c, oneRetry), false)
	wantCalls(t, m, 1)
	m, c = cut(t, 200)
	if err := get.do(c, oneRetry); err != nil {
		t.Fatal(err)
	}
	wantCalls(t, m, 2)
}

func TestSuccessAnswerThatCannotBeRead(t *testing.T) {
	for _, contentType := range []string{"application/json", "text/html"} {
		m, c := newMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", contentType)
			_, _ = w.Write([]byte("<html>"))
		})
		wantUnclear(t, create.do(c), false)
		wantUnclear(t, c.Do(ctx, "POST", "tenant", nil, &truto.Record{}), false)
		wantClear(t, get.do(c))
		wantCalls(t, m, 3)
	}
}

func TestTimeoutOfAWrite(t *testing.T) {
	m, c := newMock(t, func(_ http.ResponseWriter, r *http.Request, _ int) { <-r.Context().Done() })
	short := truto.WithTimeout(100 * time.Millisecond)
	err := create.do(c, short, truto.WithSafeToRetry(true), key)
	wantUnclear(t, err, true)
	if !errors.Is(err, truto.ErrTimeout) {
		t.Errorf("want ErrTimeout, got %v", err)
	}
	wantClear(t, get.do(c, short))
	wantCalls(t, m, 2)
}

func TestCancelledWriteKeepsTheCallersError(t *testing.T) {
	cctx, cancel := context.WithCancel(ctx)
	_, c := newMock(t, func(_ http.ResponseWriter, r *http.Request, _ int) {
		cancel()
		<-r.Context().Done()
	})
	_, err := c.Unified.Create(cctx, contacts, truto.Record{})
	if err != context.Canceled {
		t.Errorf("want context.Canceled unchanged, got %v", err)
	}
}

// A test event makes no record.
func TestTestEventsGiveNoWarning(t *testing.T) {
	for _, k := range []call{
		{"webhook", func(c *truto.Client, o ...truto.Option) error {
			return errOnly(c.Webhooks.Test(ctx, truto.WebhookTestRequest{}, o...))
		}},
		{"observability destination", func(c *truto.Client, o ...truto.Option) error {
			return errOnly(c.ObservabilityDestinations.Test(ctx, "1", truto.ObservabilityDestinationTestRequest{}, o...))
		}},
	} {
		m, c := answers(t, 502)
		wantClear(t, k.do(c))
		wantCalls(t, m, 1)
	}
}

type failingTransport struct{ sent atomic.Int32 }

func (f *failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	f.sent.Add(1)
	return nil, errors.New("connection reset")
}

// A caller's own transport says nothing about connections: assume it sent.
func TestCustomTransport(t *testing.T) {
	f := &failingTransport{}
	c := truto.NewClient("t", oneRetry, truto.WithHTTPClient(&http.Client{Transport: f}))
	wantUnclear(t, create.do(c), false)
	if n := f.sent.Load(); n != 1 {
		t.Errorf("sent %d times", n)
	}

	// A protocol registered on Go's own transport reports no connection either.
	f, own := &failingTransport{}, &http.Transport{}
	own.RegisterProtocol("custom", f)
	c = truto.NewClient("t", oneRetry, truto.WithBaseURL("custom://host"), truto.WithHTTPClient(&http.Client{Transport: own}))
	wantUnclear(t, create.do(c), false)
	if n := f.sent.Load(); n != 1 {
		t.Errorf("registered protocol: sent %d times", n)
	}
}
