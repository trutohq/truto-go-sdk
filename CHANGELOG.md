# Changelog

## 0.2.0 (2026-12-27)

A write is no longer sent again when nobody knows whether the first one went through. Before, a create whose answer was lost could make the record twice.

**What changes for you**

- A write (a create, update, delete, custom method, Custom API `POST`, `PUT`, `PATCH` or `DELETE`, MCP `tools/call` or batch request) goes out once after a 408, 502, 503, 504 or a broken connection. Before, it was sent up to 4 times. Your code now gets the error of the first attempt, sooner and more often.
- That error matches the new `truto.ErrUnclearWrite`, and its text says "This write may have gone through, so the record may already exist. Check before you send it again." The same holds for a write that gets any other 5xx, times out after it was connected, or gets a success answer that cannot be read. `errors.As` with `*truto.Error` and `errors.Is` with `ErrTimeout` work as before. Code that compares the whole error text will see the added words.
- An `Idempotency-Key` does not change this. Truto keeps the first answer under the key for 24 hours, errors and a 429 too, so look the record up and then use a new key.
- A 5xx added with `WithRetryStatusCodes` is retried for reads only.
- An error body with `truto_write_result: "unclear"` is not retried, whatever its status, also for a read, unless you set `WithSafeToRetry(true)`.
- A 425 waits for its `Retry-After` header when there is one.
- An error answer whose body breaks off keeps its status, and comes back as a `*truto.Error` with the part that arrived. Before, it was a network error, or `ErrTimeout`.
- A request that Go refuses to send, such as one with a newline in the token, fails at once. Before, it was tried 4 times.
- On a write, the `Idempotency-Key` and `X-Idempotency-Key` headers are sent in lower case. Header names have no case, so servers see no difference. Go's `net/http` repeats a write by itself when it finds the usual spelling, so your own `http.RoundTripper` does not find these headers with `Header.Get`: read `Header["idempotency-key"]`.

**New**

- `truto.WithSafeToRetry(true)` retries a write like a read, for a call that may run twice. On `NewClient` it brings back the retries of 0.1.0 for every write. `WithSafeToRetry(false)` treats a read as a write.
- `truto.ErrUnclearWrite`.

**What stays**

- Reads are retried as before. So are the `list`, `get` and `download` custom methods, and `initialize` and `tools/list` on an MCP server, which are sent as a `POST`.
- Reads and writes are retried after a 409, 425 or 429, and when no connection was made at all (refused, name not found, a failed TLS handshake). A call that makes several requests to the app can get a 429 for a later one, after an earlier one already wrote. The whole call is then retried. Use `WithNoRetry()` for a write that must never go out twice.

## 0.1.0 (2026-11-10)

First release.

- A client for the Unified, Proxy and Custom APIs and MCP, and for the admin resources in the Python and TypeScript SDKs except alarms, plus session tokens.
- Typed models generated from Truto's OpenAPI spec, with open enums and union types.
- Retries with backoff and `Retry-After` support, a per-attempt timeout, and retry and rate-limit hooks.
- Lazy cursor pagination with `Next`, `NextPage`, `All`, `First` and `Seq` (range-over-func).
- `truto.Error` with status, parsed body and headers, `ErrTimeout`, and `IsNotFound`, `IsUnauthorized` and `IsRateLimited`.
- The full integration catalog decodes. A resource method's `body` is now any JSON value (`any`), because some integrations (greythr) send a JSON array there.
- Header maps in integration configs are now `map[string]*string`, so a `null` header (which removes an inherited header) is kept instead of becoming `""`.
- Fixes to the published spec now live in `spec/overlay.json` (OpenAPI Overlay), applied by `go generate`.
- `examples/proxy` only reads; it does not update a record.
