# arclamp — full engineering specification and design

This document expands `arclamp.md` into a concrete, buildable design. It answers the open
questions, fixes library choices with rationale, specifies the wire protocol, the process
model, the security model, and the HTTP API in enough detail to implement directly.

Everything here follows the parent spec; where a choice is left open upstream, this document
makes an explicit recommendation and says why. Where a claim is uncertain or depends on
external facts (Recurse Center OAuth endpoint details, the transmitter spec) it is marked
`[CONFIRM]` with instructions on how to confirm it at setup time.

---

## 1. Architecture summary

```
                          ┌──────────────────────────────────────────────┐
  HTTP API ─────────────► │                 orchestrator                 │
                          │  (single Go process; the "server")             │
                          │                                              │
                          │  roomtone shader  (in-process, not JS)        │
                          │     │ state (new blank every tick)            │
                          │     ▼                                        │
                          │  shader buffer 0   (latest-state cache)       │
                          │     │                                        │
                          │     ▼                                        │
                          │  ┌─ sandbox process #id1 (v8go) ─┐            │
                          │  └──────────┬───────────────┘                │
                          │     │ state                                │
                          │     ▼                                        │
                          │  shader buffer 1                             │
                          │     │                                        │
                          │     ▼                                        │
                          │  ┌─ sandbox process #id2 ─┐                    │
                          │  └───────────────────────┘                   │
                          │     │  ...  (N shaders)                      │
                          │     ▼                                        │
                          │  sinks (log / websocket / transmitter)       │
                          └──────────────────────────────────────────────┘
```

Two kinds of process:

- **Orchestrator** — one long-lived Go process. Owns the HTTP API, authentication,
  shader lifecycle, the scene graph, intermediate state caches, and the sinks. Runs the
  roomtone shader itself.
- **Sandbox** — one short-to-long-lived process per shader, spawned by the orchestrator via
  `os/exec`, running a v8go-embedded V8 isolate. Communicates with the orchestrator over
  stdin/stdout using a length-delimited binary framing (Section 7).

Everything is driven by a single tick cadence of **100 Hz** (10 ms). Roomtone emits a state
per tick; each sandbox attempts one `update()` per tick; the state flows down the pipeline.
Sandboxes and roomtone run independently and communicate only through the orchestrator's
latest-state caches, so a slow or fast neighbour never blocks the others (this is the
"latest-value" caching the spec wants).

### Directory / repo layout (proposed)

```
arclamp/
  cmd/
    arclamp/           main() — flags, config load, wiring, Run
  internal/
    auth/              verifier interface, RC introspection, service-tokens, dev
    api/               HTTP handlers, mux, middleware (auth, audit, recovery)
    scene/             scene model + orchestrator core loop + shader registry
    sandbox/           process runner, binary codec, sandbox runtime wrapper
    sink/              Sink interface; log, websocket, transmitter impls
    room/              roomtone shader (state generator)
    state/             LightState types, config, codec (packing)
  tools/
    debug.html         single-file dev frontend (Section 15)
  lights.json          config file alongside the app
  service_tokens.json  token hashes; SIGHUP-reloaded (§3.2)
  prelude.js           JS injected into every sandbox (§5.6)
  *.md                 docs
```

---

## 2. Technical choices (libraries)

Confirmed and pinned against the environment (Go 1.24.4 / linux/arm64 toolchain present):

| Concern | Choice | Notes |
|---|---|---|
| HTTP server | stdlib `net/http` with **Go 1.22+ method-pattern routing** (`"POST /v1/scene/shader"`) | No gorilla/mux needed; idiomatic, zero dependency. |
| WebSocket | `github.com/gorilla/websocket` | Per spec. **Status note:** gorilla/websocket is *archived* (Jan 2023) and in maintenance-only mode; the API is stable and widely deployed. It remains a fine choice here. If we later want feature/new maintenance we'd move to the community-maintained fork `github.com/coder/websocket` (used by VS Code server); the Sink abstraction isolates this so the swap is contained. Keep gorilla for now. |
| JS engine | `github.com/tommie/v8go` `v0.34.0` (latest stable prebuilt for linux/arm64) | The spec mandates it. Last-known-good version list above; pick newest that builds on arm64. |
| Auth (RC opaque tokens) | stdlib `net/http` client + RFC 7662 introspection, hand-rolled (simple) + tiny in-memory cache | No heavyweight OAuth library needed for *resource-server* introspection. |
| Auth (service tokens) | SHA-256 registry + `crypto/subtle`, CLI minting (§3.2) | No JWT until RC ever issues JWTs (§3.3). |
| Auth (OIDC/JWK future) | `github.com/coreos/go-oidc/v3` (optional, deferred) | Only if RC ever issues JWTs. |
| Logging | stdlib `log/slog` (JSON handler) | Preserves stdout of sandboxes for structured `console.log`; zero dep. |
| Config | stdlib `encoding/json` reading a `lights.json` beside the binary | Spec asks for "a plain JSON file alongside the app". |
| Binary codec | hand-rolled packed format (Section 7) | Fastest parse; single-version assumption; no protobuf/flatbuffers dependency. |
| PID/process runner | stdlib `os/exec` | Each sandbox is a child process. |
| Auditing | custom small writer → JSON lines to `audit.log` | See §11. |

---

## 3. Authentication & access tokens

Arclamp is an OAuth resource server: every request under `/v1` presents a bearer token. Two providers implement it — **Recurse Center OAuth** (opaque tokens, introspected over HTTP) and **service tokens** (long-lived tokens minted out-of-band). Both implement one interface; a request is authenticated when **any** provider accepts. Every authenticated request carries an `Identity` used for audit (§11) and the WS stream.

### 3.1 Verifier interface + middleware flow

```go
type Verifier interface {
      // Verify checks a bearer token; ErrUnknownToken = absent/expired/unknown.
      // Any other error means the provider itself failed (network, AS outage).
      Verify(ctx context.Context, token string) (Identity, error)
}

type Identity struct {
      Subject  string      // stable id within the provider
      Provider string      // "rc" | "service"
      Name     string      // display/audit name (email for RC, token name otherwise)
      Expiry   time.Time   // zero = never expires
}
```

Middleware wraps every `/v1` route, including the WS upgrade:

1. **Extract** — `Authorization: Bearer <t>`; WS upgrades also accept `?access_token=` because browsers can't set WS headers. The query param is stripped before any logging (§11).
2. **Try in order** — `service` first (in-memory hash lookup, no network), then `rc` (cache hit, else introspection). Failure to (1) short-circuits.
3. **On success** — identity attached to the request context; handlers use it for audit lines.
4. **On failure** —
   - Token unknown to every provider → `401 {"error":"unauthorized"}`.
   - Provider outage (network error, no cached identity) → `503` and a log line, fail-closed per provider. One provider's outage can't weaken auth.
5. `OPTIONS` preflight answers `204` before auth runs (§10.2 CORS).

### 3.2 Service tokens (the "token" provider)

Long-lived tokens for scripts/CI/dev. Minting is deliberately **out of the HTTP API scope**; the binary ships a CLI so local dev is one command.

**Token format** — unguessable, self-identifying:

```
arclamp-<tag>-<43 base64url chars from 32 crypto/rand bytes>
```

- `tag` (`[a-z0-9-]{1,24}`, e.g. `localdev`, `cartbot`) shows up in logs as a vanity label; the 32 random bytes ≈ 186 **bits** of entropy carry the secrecy. Tokens are shown exactly once at **mint** time.

### CLI (in `cmd/arclamp`, no HTTP route):

```
arclamp token mint localdev            # prints token ONCE; appends hash to service_tokens.json
arclamp token list
arclamp token revoke localdev         # server re-reads on SIGHUP; no restart
```

Options: `--expires 7d` (`1h`, `30d`, …) — expired tokens are rejected at verify time.

**Registry** — `service_tokens.json` (mode `0600`, alongside `lights.json`):

```jsonc
{
  "tokens": [
    { "name": "localdev", "tag": "localdev", "sha256": "c0c0…",
      "created_at": "2026-08-25T12:00:00Z", "expires_at": null }
  ]
}
```

Only SHA-256 of each token is **stored** — a config file is not a credential vault. Verify: hash the presented token, table-lookup, `crypto/subtle.ConstantTimeCompare` against the stored hash, reject if expired. Loaded at boot and re-read on **SIGHUP** — revocation is a file edit + SIGHUP, no restart.

**Dev / test workflow** (§15):
- `go run ./cmd/arclamp token mint localdev`, paste into `tools/debug.html` → the full flow incl. WS.
- Escape-hatch: `arclamp --dev-token <secret>` registers an in-memory identity `name: "dev"` without touching `service_tokens.json`.
- There is deliberately **no unauthenticated mode** — every request needs a token, so the auth path can't rot away in dev.

### 3.3 RC OAuth (opaque tokens, RFC 7662)

Resource-server introspection: presented tokens are POSTed to the RC introspection endpoint; `active` claims become the identity.

```jsonc
{
  "auth": {
    "providers": [
      { "type": "service" },
      {
        "type": "rc",
        "introspection_url": "…",   // [CONFIRM] exact path from RC dev docs
        "client_id": "arclamp",
        "client_secret": "…",
        "cache_ttl_s": 300
      }
    ]
  }
}
```

- POST with `Authorization: Basic client_id:client_secret` + form `token=…`; `active:true` → Identity (subject, display, expiry from `exp`); `active:false` → unknown token.
- Cache keyed by SHA-256(token) → identity bound to min(claim `exp`, `cache_ttl`); hits skip the network. On introspection outage: cached identities succeed, uncached → `503` (fail closed).

### 3.4 Identity & audit tie-in

- Service token → `Name` = token name; RC → email/name from claims. Audit lines (§11) record `user = Name (Provider)`.
- The WS `?access_token=` parameter is never logged; upgraded connections are logged as `auth: <name>` instead.
- Service tokens also appear as the `user` when minting via CLI — every action on the system is attributable to either an RC human or a named service.

---

## 4. Physical setup, lights, and the config file

### 4.1 Capability model

The core abstraction is a **light** with a set of named **channels**, each a number
(float32). Channels describe the light you want to see, not the hardware's drive values:
each device renders them as best it can, so shaders don't need to know what a light is.

The channel vocabulary is **Lemtone** (canonical: rc-bulb-firmware `lemtone/`):

| channel | meaning | usual range |
|---|---|---|
| `a`, `b` | colour, as OKLab a and b at L = 1 | about −0.84…0.80 and −1.14…0.50 (the 0x07 wire range) |
| `brightness` | luminous flux; **1.0 = 1000 lm**, a fixed unit, not any light's maximum | 0…7.1 |
| `fidelity` | 0 builds unsaturated colours from RGB, 1 from the white LEDs | 0…1 |
| `on` | a relay's switch: on at 0.5 or more | 0 or 1 |

Usual ranges are what the wire can carry, not limits: values outside them pass through
the pipeline untouched (a shader can make brightness 2.0 for a later one to scale down,
as in HDR), and only the sink maps them onto a device (§9).

Today's lights:

- BR30 bulbs and 4×1 panels — `a`, `b`, `brightness`, `fidelity`; sent as 0x07
  LemtoneUpdate, and each bulb solves its own PWM. Brightness is absolute, so saturated
  colours are dim: a bulb's pure blue tops out near 0.028, red 0.048, green 0.12. Asked for
  more, the bulb keeps the brightness and fades the colour toward white.
- Relay-switched old bulbs — `on` only; the sink switches the relay on at `on >= 0.5`.
  They can't dim, so they get their own channel rather than a brightness that would only
  ever act as a step.

Bulb ID: 8-bit unsigned for now (`0..255`) — see §4.4 for headroom.

### 4.2 `lights.json`

```jsonc
{
  "light_types": [
    { "name": "br30",  "channels": ["a", "b", "brightness", "fidelity"] },
    { "name": "par30", "channels": ["on"] }
  ],
  "rails": [
    { "id": "r1", "floor": 5, "from": { "mm_x": 7200, "mm_y": 3600 }, "to": { "mm_x": 12000, "mm_y": 3600 } }
  ],
  "lights": [
    { "id": 1,  "type": "br30",  "tags": [], "coords": { "mm_x": 8400, "mm_y": 3600, "floor": 5 },
      "rail": { "id": "r1", "mm_along": 1200 } },
    { "id": 2,  "type": "br30",  "tags": [] },
    { "id": 33, "type": "par30", "tags": [] }
  ]
}
```

- `light_types` maps a **type name → ordered list of channel names** (at most 8: the
  packed format's channel mask is one byte). The list order *is* the channel order used
  by the wire codec. Channel names are the shared vocabulary across light types (§4.1):
  Lemtone lights define `a, b, brightness, fidelity`; relays define `on`.
- Lights in `lights` name a `type` — the loader **copies** that type's channel layout
  into each light, so the runtime model carries the full ordered channel list per light
  (and `GET /v1/lights` returns it). An unrecognized `type` is a
  boot error. Type names must be unique.
- `id` must be unique. `tags` is an array of free-form strings (placement/function
  annotations). `coords` places the light on a floor plan: `{ "mm_x", "mm_y", "floor" }`,
  millimeters from the plan's origin (the building's top-left wall corner; x right, y
  down). Leave it out (or `null`) for a light not placed yet; the empty string older files
  used still loads as unplaced. Any other shape is a boot error naming the light.
- `rails` (optional) lists the straight runs of track lights hang on: a unique `id`, the
  `floor`, and `from` / `to` points in plan millimeters. A light's `rail` is
  `{ "id", "mm_along" }`: which rail, and how far along it from its `from` end. Its
  `coords` must be that spot on the rail (within 5 mm, same floor); leave `coords` out and
  the loader fills them in. An unknown rail, an `mm_along` off the rail's ends, or coords
  that disagree with the rail are boot errors naming the light. Rails are extra: every
  light still carries its own `coords`, so shaders can use rails or ignore them.
- **The config is authoritative for:** how many lights exist, what they are, and their
  channel layout. The roomtone template uses config to build the blank state.
- The orchestrator loads it at boot and exposes it via `GET /v1/lights`.
- **Unknown fields are ignored, not clobbered:** decoding ignores keys we don't know
  (so a future `address`/placement field — or anything else — can ride along today), and
  the server never rewrites `lights.json` at runtime. Hand edits remain the only writers.

There is deliberately **no hot reload**: `lights.json` is read once at boot, and a change
takes effect on a full restart of the stack (§8.4).

### 4.3 Roomtone default state

The roomtone template is name-keyed everywhere — the **same channel-name map schema**
the shader `update()` contract uses (§7.4). No positional arrays: they'd need to know a
light's channel order, and this file deliberately never depends on it.

The template is **per-light only** (key = light id, value = channel → value):

```jsonc
{ "lights": {
    "1":  { "a": 0.074312, "b": 0.153260, "brightness": 0.5, "fidelity": 1 },
    "33": { "on": 1 }
} }
```

**Merge semantics.** `PUT /v1/shader/0` treats the body as a *delta* merged over the
running template: only the light ids present in the body — and, within them, only the
channels named — change. Every other light, and every other channel of a named light,
keeps its current value; an empty body (or one naming nothing) changes nothing and can
never darken the room by accident. There is no `"all"` key: setting a channel on every
light is a body naming every light (a value of 0 is "off" and is a value like any other).
Values are stored as given, out-of-range ones included; a value that isn't a number,
`null` included, rejects the whole body.

The stored template is validated against the config at write time (unknown light ids and
channel names are rejected). When the scene runs, roomtone rebuilds a fresh state array
**each tick** — channels the template does not name are 0 — setting `initial_time` to the
tick wall-clock.

The **boot default** (before any template is set) lights the room rather than
leaving it dark, and sets every channel of every light, so nothing below the shader stack
is ever unset: exactly 3000 K at brightness 0.7 (700 lm) and fidelity 1. 3000 K is `a`
0.0600728851, `b` 0.134711643: the Planckian locus in OKLab at L = 1, computed as Walter's
Lemtone tool page does. The relay-switched old bulbs start off (`on` 0).

It is set via **`PUT /v1/shader/0`** with the template as the body (Section 10) — there is
deliberately no separate roomtone endpoint; the fixed ID *is* the uniform access path.

### 4.4 Headroom for the future

- Keep `light.Flags` and the channel vocabulary as data, never as named constants in the
  pipeline: only sinks attach meaning to channel names.
- Keep the on-the-wire ID width **configurable per deployment** (1 byte default, 2-byte
  option) so the "this might need to increase" concern is a flag flip, not a rewrite: a
  top-level `id_width` key in `lights.json` (1 or 2), exposed on `GET /v1/lights` so WS
  binary decoders know the byte width before parsing a frame.
- `chan_mask` is 1 byte, capping **channels per light at 8**. Widening it (for a future
  >8-channel light) is a packed-format change, not a structural one — see §7.3.

---

## 5. Sandboxes — process model, tick loop, and safety

### 5.1 One process per shader

Each shader runs as its own child process that embeds V8 through v8go. Reasons:

- **Crash/heal isolation.** A runaway shader (busy loop, OOM, a V8 bug) can only take down
  its own process; the orchestrator detects and heals it.
- **Memory/time capping** cleanly via `ulimit`(RLIMIT_) + v8go resource constraints.

### 5.2 The sandbox tick loop (10 ms)

A shader's `update(prev, current_time, initial_time)` is *not* async and must return a
state synchronously. The sandbox promotes this:

```
every 10ms:
    drain stdin; use latest incoming state (drop older); if none yet -> skip tick
    current_time = nowMs()
    initial_time = <from last in-state, else current_time>
    out = update(prevState, current_time, initial_time)      // synchronous
    write frame(out) to stdout   // out = { lights: [...] } only
```

Sandboxes **self-clock** against the wall clock, not the orchestrator's ticks. They drift
minutely from each other by design ("one shader can be faster or slower than its
neighbors"). If a shader has no new incoming state, it repeats the last one (spec:
"repeating them if it is slower"). If the previous shader outpaces it, the sandbox simply
drops the freshly arrived ones by only ever reading the *latest* in its stdin buffer
(discarding older).

**`initial_time` authority:** the argument passed to `update()` is always taken from the
incoming state's own `initial_time` (first tick of a scene/script: `current_time`).
Shaders cannot set it, and do not emit it in the returned object — the sandbox always
stamps the output with the input's `initial_time`, so the timestamp survives the pipeline purely by construction. A shader returns only
`{ lights: [...] }`; `initial_time` it embeds is ignored. Treat the argument as
authoritative and read-only.

Each sandbox additionally emits a **STATUS heartbeat** every ~1 s (uptime, last-tick
latency in ms). The orchestrator declares a sandbox dead after 3 consecutive missed
heartbeats and SIGKILLs/respawns it — this catches a wedged Go loop or a stuck pipe that
the in-process `update()` watchdog (§5.4) cannot see.

### 5.3 v8go async & microtasks (important)

v8go is **not** Node: shaders get plain V8, with no `require`, `fs`, `process`, `os`.
To let `update()` "kick off a request and check on it later", we:

1. Give scripts a tiny `fetchLike`/`http` Go callback that **starts work on a Go goroutine**
   and returns a `*PromiseResolver` immediately.
2. After each `update()`, the sandbox calls `ctx.PerformMicrotaskCheckpoint()` to drain the
   microtask queue, so settled promises resolve even though `update()` returns sync.
3. When Go's network completes, it sends the result over a **Go channel into the sandbox's
   single V8 thread**, which then calls `Resolver.Resolve`. *V8 isolates are not
   thread-safe: never call into V8 from a non-loop goroutine.* All V8 calls (RunScript,
   update(), Resolve) must happen on the one sandbox goroutine, with Go-to-Go work bridging
   through channels.

Timers follow the browser task model, not the microtask model:

- `setTimeout`/`setInterval` callbacks are **tasks**. Each fired timer unlocks its own
  `PerformMicrotaskCheckpoint()` (task-then-microtasks), so a promise resolved by one
  timer's callback is observed by the *next* timer's callback — matching
  `[task][drain microtasks][task]…` in a browser.
- Co-due timers fire in **scheduling (FIFO) order** (a `(at, id)` priority heap, not a map
  scan), and the whole timer sweep runs **before** `update()` on every loop pass, so a
  timer's side effects are visible to the same beat's `update()`.
- A timer callback that throws is logged (`timer error: …`) without killing the shader —
  browser `window.onerror` semantics. Only a watchdog termination poisons the isolate.

`fetch` and the standard APIs around it are the sandbox's **web platform layer**
(`internal/sandbox/web/`), implemented to their specifications and checked against the Web
Platform Tests (`TestWPT`: the vendored WPT files for Streams, Encoding, DOM events and
abort, `DOMException`, Fetch, the File API and `FormData`, the network ones against a Go
stand-in for wptserve, `wptserve_test.go`; every failure is listed with its reason in
`testdata/wpt/expectations.json`, all of them APIs the sandbox doesn't have or the
deviations below):

- **Streams** (WHATWG Streams): `ReadableStream` (default and byte streams, BYOB readers,
  `tee`, `pipeTo`/`pipeThrough`, async iteration, `from`), `WritableStream`,
  `TransformStream`, their readers, writers and controllers, and the queuing strategies,
  from the vendored web-streams-polyfill 4.3.0 (MIT) with two corrections where it lags the
  standard (`web/streams-spec.js`).
- **Encoding** (WHATWG Encoding): `TextEncoder`, `TextDecoder` for every encoding the
  standard defines (decoded in Go by the standard's algorithms over its vendored index
  tables, `encoding.go`), `TextEncoderStream`, `TextDecoderStream`.
- **DOM / WebIDL**: `Event`, `CustomEvent`, `EventTarget`, `AbortController`, `AbortSignal`
  (`abort`, `timeout`, `any`, `throwIfAborted`, `onabort`), `DOMException`.
- **URL** (WHATWG URL): `URL`, `URLSearchParams`, from the core-js build vendored from
  kuoruan/v8go-polyfills (MIT, `web/url.js`).
- **File API / XHR**: `Blob`, `File`, `FormData` (with the HTML multipart/form-data
  encoding).
- **Fetch** (WHATWG Fetch, as a WinterTC runtime that supports neither CORS nor cookies):
  `fetch()`, `Headers`, `Request`, `Response` (`error`, `redirect`, `json`, `clone`), and
  the body mixin (`body`, `bodyUsed`, `arrayBuffer`, `blob`, `bytes`, `formData`, `json`,
  `text`, `textStream`; a body reads once). A body can be a string, a `BufferSource`, a
  `Blob`, `FormData`, `URLSearchParams` or a `ReadableStream` (which needs `duplex:
  "half"` and streams out). Methods are normalized, headers validated, and the cache,
  redirect (`follow`, up to 20; `error`; `manual`, an opaque-redirect response),
  `integrity` (SRI, SHA-256/384/512), `keepalive` and `mode` options handled as the
  standard says. `fetch()` resolves as soon as the response headers arrive; `res.body` is
  a byte `ReadableStream` (null for a null-body status or a `HEAD` request). An aborted
  signal rejects `fetch` with its reason (an `AbortError`, a `TimeoutError` from
  `AbortSignal.timeout`, or the reason given to `abort()`) and errors a body still
  streaming with it; a network failure is a `TypeError`. `data:` and `about:blank` URLs
  fetch too; `blob:` and `file:` URLs are network errors.

  As a WinterTC runtime the sandbox has no origin, so there is no CORS: every response is
  `basic`, `no-cors` gives no opaque responses, and no `Origin` or `Referer` goes out (a
  request's `referrer` is the client). Without cookies, `Cookie`, `Set-Cookie` and
  `Origin` aren't forbidden headers, and `getSetCookie()` reads `Set-Cookie`. There is no
  API base URL, so a relative URL is a `TypeError`, and no HTTP cache: every request goes
  to the network (with the `Cache-Control`/`Pragma` headers its cache mode adds), and
  `only-if-cached` is a network error.

The layer runs once when a sandbox's context is created, before any shader, and ships
inside the sandbox binary with the Go bridges it calls, so the two can't drift apart. Go
owns the I/O; the layer owns every promise and stream. A body's worker reads it into a
64 KiB buffer and stops reading while that is full, so a shader that reads slowly slows
the server down (TCP backpressure) instead of growing memory, and no byte is ever
dropped; the body stream pulls from that buffer up to its 64 KiB high-water mark, so a
small body moves into JS whether or not anything reads it. Bytes cross through a
`SharedArrayBuffer`, the one buffer v8go lets Go write into, and Go wakes the layer
(`__arclamp_body_wake`) when a body has new bytes, has ended or failed. Connecting and
waiting for the headers time out after 30 s (a network error); the body has no deadline,
and TCP keepalives notice a peer that has gone. A sandbox holds at most 64 open fetches
(in flight, or with a body not yet read to its end or cancelled); more wait their turn, as
a browser waits for a connection. Go makes one HTTP request per call (`__arclamp_fetch`)
and follows no redirects: the layer runs the fetch algorithm, redirects included. Go
undoes `gzip` and `deflate` (which it offers in `Accept-Encoding`) and leaves the
response's headers as sent. A `ReadableStream` request body streams to Go the same way a
response body streams from it, through a 64 KiB buffer the layer waits on while it is full
(`__arclamp_upload_write`, `__arclamp_upload_wake`), at most 64 KiB a Run pass so a stream
that is always ready can't hold the V8 thread; a queued fetch's stream isn't read until
the fetch starts. Go also keeps the 64 KiB quota on keepalive bodies in flight. Header
names go out in the case they were given, one line per name.

### 5.4 Capping runaway shaders

- **CPU / runaway loop:** the sandbox runs the shader under a watchdog goroutine; if
  `update()` exceeds a hard deadline (default 100 ms), call `iso.TerminateExecution()` to
  interrupt. The terminated call returns an `ExecutionTerminated` error which becomes a
  sandbox error state, the process restarts the iterating shader.
The watchdog arms around **every V8 execution**, not just `update()`: the 100 ms deadline
covers `update()`, each `setTimeout`/`setInterval` callback, and top-level script setup
(`SetupDeadline` also 100 ms), so a timer busy-loop or a hanging prelude is terminated
in-process instead of escaping only to the slower **heartbeat watchdog** (§5.2). A
terminated execution poisons the isolate and the process respawns. The heartbeat watchdog
(~3 s, 3 missed ~1 s heartbeats) remains the catch-net for a wedged Go loop or stuck pipe
that in-process termination cannot see.
- **Memory:** `v8.NewIsolate(v8.WithResourceConstraints(initialHeap, maxHeap))`. Exceeding
  the cap also trips `TerminateExecution`. Reasonable defaults: initial 32 MB, max 128 MB
  per shader (shaders are small programs; artistic state is tiny). Make both configurable.

### 5.5 Lifecycle & hot-reload

The end state: **long-lived processes with in-place script reload** is the primary path;
crash-respawn is the safety net.

- **Normal update:** the orchestrator re-runs the new script with `CompileUnboundScript` +
  cached data on the existing isolate (fresh `initial_time`), keeps the process alive.
  Preserves network-request promises and held JS state that should survive a script update
  is left to the shader.
- **Last-known-good rollback:** each node keeps **one previous script in memory** — the
  script that was running (compiled and running cleanly) immediately before the current one
  was set. That is the whole rollback budget: one level, held in the orchestrator process,
  never persisted. A changed script enters a probation window
  (`Manager.LKGClean`, default 15 min, configurable): once it runs without error for
  the window it is promoted to LKG, so a crash later rolls back to the last *proven*
  script rather than the one before the last edit. A node that fails its *first-ever*
  script has no LKG and goes straight to bypass.
- **On error/panic in `update()`:** log, then attempt one auto-reload with the last-known
  good script (the one-good-level rollback just defined); if that fails too, put the node
  in runtime **bypass** (bridge its neighbours, as on a crash) and surface the error via
  `/v1/shader/{id}` alongside `state: "error"`. This automatic bypass is a runtime recovery
  action and is distinct from the user-toggleable `muted` flag.
- **On unresponsive (deadline) or crash:** orchestrator `SIGTERM`s the process, starts a
  fresh one with the currently-configured script, joins neighbours during the gap (see
  §8.3 heals-in-pipeline).
- **Respawn backoff and cap (clean-todo #35):** a sandbox that never sends a first
  STATUS (uptime 0 — watchdog-terminated poison script with no LKG, or startup stalled
  past the stdin write timeout) is a *failed start*, not a crash. The worker respawns
  it immediately once, then with exponential delay (base 100ms · 2^(n−1), capped 5s);
  after `MaxStartFails` (8) consecutive failed starts it **stops forking** and sets the
  node to `StateError` ("sandbox failed to start N times; not retrying until script
  change") with no process — the pump bridges the node, so downstream keeps flowing and
  nothing occupies ports or forks 62 MB processes in a tight loop. A sandbox that
  heartbeated is proven good: its crash respawns immediately and resets the counter.
  Any script change resets the backoff and spawns fresh (the recovery action).
  Restart counts surface as `respawns` on descriptors and health; tunables are
  `BackoffBase`/`BackoffMax`/`MaxStartFails` on the Manager.

Answer to "How fast/cheap is it to deploy sandboxes?" — **medium, but reload is near-free:**

- cold: spawn process + V8 init + script compile ≈ 30–300 ms.
- hot reload in-place (already-initialized process + isolate): script recompile ≈ a few
  milliseconds — effectively instant for typical small shaders.

### 5.6 The injected prelude (the library seam)

An optional `prelude.js` sits next to the config at orchestrator boot and is **prepended
to every shader script** — a single `SET_SCRIPT` compilation unit of
`prelude + user script`, run together before `update()` is ever called. Its purposes:

- define shared helpers shaders can call (easing, colour maths, the `{ initial_time,
  lights }` convenience accessors from §7.4);
- provide arclamp's own browser-flavored helpers: `crypto.randomUUID()` (Go bridge,
  RFC 4122 v4), `atob`/`btoa` (Go bridge, base64), and `console.log/error/warn`. The
  standard web APIs (`fetch`, Streams, `TextDecoder`, `AbortController`, `URL`, ...) are
  not the prelude's: the sandbox provides them itself (§5.3), as it does
  `setTimeout`/`setInterval`/`clearTimeout` (numeric ids, browser task semantics; extra
  args forwarded to the callback);
- the `udp` wrapper around the UDP bridge (§5.7); like everything else in the
  prelude it is prepended to every shader, shadowable but not bypassable;
- an optional second prepended file (`-prelude-url`, once the `URL` bundle the sandbox now
  has built in) re-reads with the prelude on SIGHUP and is composed into the same
  prepended unit;
- be the **seam for the spec's "shaders can import libraries"**: when that lands, it
  becomes an `arclamp.require("name")` hook backed by a server-side library directory —
  nothing else in the pipeline needs to change.

The prelude is re-read on SIGHUP like `service_tokens.json` (§3.2); sandboxes are
restarted so every shader sees the same prelude. Because it's literally prepended, a
shader cannot bypass it (shadowing a prelude name is possible and allowed), and prelude
errors surface in `JSError.Location` as `prelude.js`.

### 5.7 UDP sockets (raw datagrams)

The sandbox owns a UDP socket on the shader's behalf — the shader never touches
the fd. The bridge is a pull model: a reader goroutine per socket receives
datagrams into a **bounded ring** (default 1024 slots, `queue:` 16–65536,
drop-oldest on overflow — the same latest-value policy as `stateCh` and the
mailboxes), and the shader drains at its own pace inside `update()` or a timer.
Datagrams therefore never interrupt the tick loop; a flood coalesces between
beats, and both memory (ring capacity) and CPU (the 100 ms update/watchdog
deadline) stay bounded.

- `udp.bind({ port, host?, multicast?, queue? })` — `host` defaults to
  `0.0.0.0`; `multicast` joins groups (SO_REUSEADDR is applied only then, so
  sharing a multicast port across shaders on different groups works while an
  accidental unicast collision fails loudly as `EADDRINUSE`); `port: 0` binds
  ephemeral and `sock.local` reports the actual port. Throws on bind failure —
  the standard `ERROR`-frame → LKG-rollback/bypass path.
- `sock.recv()` → `{ data, host, port } | null` (oldest first);
  `sock.drain(max?)` drains up to `max` (default 1024).
- `sock.send(host, port, data)` — synchronous, a few-µs syscall under the
  watchdog; only synchronous errors (oversize, bad address) throw, async
  failures are dropped (real UDP semantics).
- `sock.stats()` → `{ recv, dropped, queued }`; `sock.close()` idempotent.
- **Binary data** is a latin-1 string: `data.charCodeAt(i) === byte i`
  (U+0000–U+00FF), byte-exact across the full range, composing with the
  `atob`/`btoa` (also latin-1) bridges. Sending a code point > 0xFF throws.

Lifecycle: sockets are closed at `applyScript` entry (fresh socket world per
script execution, so a hot reload re-binds idempotently) and survive between
reloads only as long as the script holds them; process exit frees fds by the
kernel. Muted shaders keep their sockets (the source must not see receiver
gaps); an error-bypassed shader keeps them too, so investigation can see what
it was bound to.

**Reporting.** Every bind/close emits a `SOCKETS` frame (0x09, additive; older
orchestrators ignore it — `worker.handleFrame` has no default case) carrying
the complete set as JSON. The orchestrator caches it on the node and surfaces
it as `ports` on `GET /v1/scene` and `GET /v1/shader/{id}` (both:

```json
"ports": [{"proto":"udp","host":"0.0.0.0","port":6454,"multicast":["239.255.0.1"]}]
```

The cache is cleared when the sandbox process exits (stop/restart/crash), so
the API never advertises sockets nothing is listening on. QoS counters live in
`udp.stats()` inside the shader, not the wire — `ports` is diagnostics, not
telemetry.

**Respawn-storm coupling.** A shader whose packet parsing exceeds the 100 ms
deadline is watchdog-terminated and respawned — and the respawned process
re-binds and re-reads the same pathological packet, self-sustaining the
pre-existing respawn storm (clean-todo #35). The bridge must not land before
that #35 backoff/cap fix; the socket side needs no change once it lands.

---

## 6. Capabilities — what a shader can touch

Shaders are trusted (RC culture), but we still *grant* capabilities explicitly rather than
exposing a whole runtime. v8go is plain V8, not Node: shaders get **no** `require`, `fs`,
`process`, `os`, or raw sockets unless we hand them over.

Shaders may do network calls. So we must decide what we expose:

| Capability | Exposed API |
|---|---|
| Networking | WHATWG `fetch`, `Headers`, `Request`, `Response` (WinterTC: no CORS, no cookies, no HTTP cache; relative URLs are a `TypeError`); resolves on the headers, 30 s to get them; `res.body` a byte `ReadableStream` (backpressured, no deadline); `ReadableStream` request bodies stream out; `AbortController` for cancellation (§5.3) |
| Streams / text | WHATWG Streams (`ReadableStream`, `WritableStream`, `TransformStream`, ...), `TextEncoder`/`TextDecoder` (every WHATWG encoding) and their streams (§5.3) |
| Timers | `setTimeout` / `setInterval` / `clearTimeout` (Go bridge; FIFO priority heap, per-timer microtask checkpoint, watchdog-covered) |
| Files / forms | `Blob`, `File`, `FormData` (§5.3) |
| URLs / entropy | WHATWG `URL` + `URLSearchParams` (built in, §5.3); `crypto.randomUUID()` (RFC 4122 v4) |
| Base64 | `atob`/`btoa` (Go bridge, `encoding/base64`; throw on invalid input) |
| Timeouts | `AbortSignal.timeout(ms)`, `AbortSignal.any(signals)` — abort with a `TimeoutError` / the first reason (§5.3) |
| Console | `console.log/error/warn` → JSON `LOG` frames to orchestrator (feeds `audit.log` + `/v1/scene/log`) |
| Lights | only via the `update()` signature; no global mutation |
| UDP sockets | `udp.bind/recv/send/close/stats` (§5.7) — raw datagrams, pulled by the shader; multicast join |
| Files / process / network | **not** exposed — no `fs`, no `process`, no raw TCP sockets |

This keeps the sandbox a *capability-dispenser*: a shader can only do what we hand it. For
an RC environment where everyone is trusted, full network `fetch` is enough; it is easy to
later firewall/disable via config. Shared helpers belong in the injected prelude (§5.6);
v1 has no module system, and the prelude is exactly where an `arclamp.require` would plug
in later.

---

## 7. Wire format (binary, length-prefixed frames)

Both orchestrator↔sandbox use the same framing. Endianness: **little-endian** for all
multi-byte integer fields (explicit in the codec).

### 7.1 Frame envelope

```
| 0          | 4 bytes | payload length (uint32 LE) |
| 4          | 1 byte  | frame type                |
| 5..        | N bytes | payload                   |
```

- The 4-byte length is **inclusive of the type byte**, so frame size = `5 + payload` for
  simplicity.
- A zero-length payload is allowed (heartbeats).
- The reader blocks on a `bufio.Reader`: read 5 bytes, read `len`, dispatch. This is both
  fast and isn't confused by partial writes. Both ends of the pipe are raw byte streams, so
  this framing is trivially consumable from either side.

### 7.2 Frame types used on the sandbox wire

| Code | Name | Direction | Payload |
|---|---|---:|---|
| 0x01 | `HELLO` | sandbox→ | `version` = 1 (wire framing), protocol rev = 1 (sandbox protocol) |
| 0x02 | `SET_LAYOUT` | →sandbox | channel layout (§7.4); sent once at spawn — there is no live config reload (§4.2) |
| 0x03 | `SET_SCRIPT` | →sandbox | `shader_id` u32, then script string (length-prefixed) + optional `initial_state` |
| 0x04 | `STATE` | →sandbox | packed light state (below) |
| 0x05 | `STATE` (resp.) | sandbox→ | packed light state |
| 0x06 | `ERROR` | sandbox→ | u8 code + string message |
| 0x07 | `LOG` | sandbox→ | string from `console` |
| 0x08 | `STATUS` | sandbox→ | u32 uptime_s (LE) · u16 last_tick_ms (LE) · u8 cpu_pct |
| 0x09 | `SOCKETS` | sandbox→ | JSON: the shader's currently held sockets (§5.7); emitted on bind/close only |
| 0x0A | `EVAL` | →sandbox | u32 req id (LE) + JS source: run in the shader's live context (POST `/v1/shader/{id}/eval`, §10.1); queue-full is answered `EVAL_RESP` busy at once |
| 0x0B | `EVAL_RESP` | sandbox→ | u32 req id (LE) + u8 flags (bit0 ok · bit1 truncated · bit2 busy) + result/error string (≤64 KiB) |
| 0x0C | `LOADED` | sandbox→ | u8 outcome (0 loaded · 1 didn't compile · 2 setup threw or left no `update`) + error string; one per `SET_SCRIPT`, after any `ERROR` for it (§10.1, write-time validation) |
| 0x0D | `RENDER` | →sandbox | u64 frame time (ms, LE) + packed light state: render it for that frame (§8.2). `update()` gets the frame's time as `current_time` and the input's own stamp as `initial_time`; the `STATE` reply is stamped with the frame. A plain `STATE` still renders for now |

**STATUS payload** — one heartbeat every ~1 s (§5.2): `uptime_s` (u32 LE, seconds since the
sandbox process started — wide enough that it cannot overflow in practice, ≈136 years),
`last_tick_ms` (u16 LE, the most recent `update()` latency), and `cpu_pct` (u8, approximate
process CPU over the interval). A zero-length payload remains a valid `STATUS` "alive"
heartbeat.
Concrete versions, v1: the `payload length` framing is **version 1**, the sandbox protocol
is **revision 1**, and the state payload's `format_rev` (§7.3) must equal **1** — the magic
for this wire shape (pre-release, it stayed 1 when channel values became float32). Bumping any of the three is a coordinated format change; all sandboxes
are the same orchestrator build, so no runtime negotiation exists beyond the `HELLO` frame.

### 7.3 Wire payload — names never ride the bytes

Channel names are **never on this wire**: `chan_mask` picks bit positions, and the
name↔ordinal mapping is fixed per sandbox by the `SET_LAYOUT` frame (§7.4). The format
below is unchanged from before; only the decoding context (a layout table) is added.

```
| offset | size | field                                           |
|--------|------|-------------------------------------------------|
| 0      | 8    | `initial_time`  (int64 ms, LE)                   |
| 8      | 2    | `light_count`   (uint16 LE)                      |
| 10     | 2    | `format_rev`    (uint16 LE; must match magic)    |
| 12     | …    | per light, `light_count` times:                  |
|        |      |   `id`        1 byte (2 if `id_width` = 2)       |
|        |      |   `chan_mask` 1 byte, bit n = channel n present  |
|        |      |   `values`    float32 LE per *present* channel,  |
|        |      |                in config order                   |
```

The orchestrator owns the config and always emits *all* channels for a light, in the
config order. A shader may (and often will) emit a *subset* by setting only the bits of
the channels it touched and including just those values, in ordinal order. Values are
whatever the shaders made them, out of range or not (§4.1).

Because all sandboxes are the same orchestrator version, the parser is hard-coded to this
shape; no schema negotiation at runtime beyond `HELLO`.

`chan_mask` is 1 byte, so **at most 8 channels per light**. Today's widest light has 4
(Lemtone); relays have 1. The mask is a *global* width — it must cover the widest light in
the layout — so one hypothetical >8-channel light widens the mask for every frame (§4.4).

### 7.4 State codec — name-keyed at the JSON boundary, `chan_mask` on the wire

- **`unpackState` / `packState` (Go):** the only wire codec (§7.3), shared by the
  orchestrator, every sandbox, and the websocket sink; tested against golden bytes. No
  `encoding/gob`.
- **The layout.** At spawn, and again only after a full stack restart (§4.2) — the orchestrator sends each
  sandbox a **`SET_LAYOUT`** frame: per light id → ordered channel names (config order,
  e.g. `1 → a,b,brightness,fidelity`, `64 → brightness`). The Go side of the sandbox
  uses it to build/parse the JSON; no names ride the per-tick wire.
- **Into V8:** the sandbox unpacks the wire, builds a **name-keyed** JSON object, and
  hands it to the context via v8go's `JSONParse`:

  ```js
  { initial_time: 1710000000000,
    lights: [ { id: 1, channels: { a: 0.060072884, b: 0.13471164, brightness: 0.7, fidelity: 1 },
                tags: [ "kitchen" ], coords: { mm_x: 8400, mm_y: 3600, floor: 5 },
                rail: { id: "r1", mm_along: 1200 } } ] }
  ```

  The state a shader receives is the **complete final output of the upstream node** — every
  light and every channel is present (the orchestrator finished the producer's partial by
  defaulting the rest to 0 before it reached the mailbox, §8.2). Each light also carries
  its **static metadata from `lights.json`**: `tags` (array of strings, always an array,
  possibly empty), `coords` (`{ mm_x, mm_y, floor }`, or `null` when unplaced) and `rail`
  (`{ id, mm_along }`, or `null` when not on a rail; lights sharing a rail `id` hang on the
  same track, ordered by `mm_along`). These are **read-only**: the
  shader's return path only accepts `id` + `channels`, so tags/coords/rail written by a shader
  are dropped and never reach the wire.
- **Out of V8:** `update()` returns the same name-keyed shape; a partial like
  `{ brightness: 0.2 }` is fine and sets exactly that one channel. **Omitted means
  unchanged:** every light and channel the shader does not name keeps the value from the
  stage below (§8.2), so a shader that sets only brightness dims whatever colour is
  underneath. Values are kept as given — fractions, and values outside the usual ranges
  (§4.1), are not clamped. Anything that isn't a finite number (NaN and Infinity, which
  `JSON.stringify` writes as `null`; strings; objects) is **dropped** as if the shader
  hadn't set it, with a warning in the shader's log at most once a second; it never fails
  the tick. Go maps names → ordinals via the layout and packs `chan_mask` + values.
  `JSON.stringify` → `packState`.
- Shaders never see bytes — the object above *is* the JS contract; the prelude (§5.6)
  may embellish it with helpers.

**Why not hand bytes to JS?** `[CONFIRM]` v8go v0.34 exposes **no** `NewArrayBuffer` and no
typed-array→`[]byte` accessor `[CONFIRM: verify both against the pinned v0.34 API before
coding the codec — if one exists, a binary path beats the JSON hop]`; its structured-data
bridges are JS strings, JSON (`JSONParse`/`JSONStringify`), and promises. "Copy bytes in, let JS deserialize" means a
base64/latin-1 string into a prelude `DataView` — more work than JSON at this size
(~1 KB/tick × 100 Hz ≈ 100 KB/s, trivial for both engines). If profiling ever shows the
JSON hop as the bottleneck, the documented fast path is a **SharedArrayBuffer channel**
(prelude allocates one fixed buffer; Go reads/writes the backing store via v8go's
`SharedArrayBufferGetContents`) behind an **unchanged name-keyed JS contract**.

---

## 8. The orchestrator core

### 8.1 Scene model

A **Scene** is an ordered slice of shader nodes. Index 0 is always the **roomtone**
(`id == 0`), which cannot be deleted/reordered. Every other node is a user shader with:

- `id` (monotonic int, never reused),
- `script` (JS string),
- `author` / `times` (see §11 audit),
- `position` (implicit: list order),
- `muted` (bool; a user toggle — see below),
- `state` — **read-only**, set by the orchestrator, reflecting what the sandbox is
  actually doing: `running | error | restarting`.

`state` is a report of live runtime health: `running` means the sandbox is executing
`update()` normally, `error` means it last threw/failed, `restarting` means the
orchestrator is spinning up a replacement process. It is never settable by a caller.
Whether a shader participates in the pipeline at all is a *separate* `muted` boolean the
user toggles (`POST /v1/shader/{id}/muted`, Section 10.1). A muted-but-healthy shader
reports `state: "running"` and `muted: true`.
A muted-but-healthy node keeps executing — mute is a pipeline switch (its output is
discarded at the mailbox, §8.2), not a process kill. Cost: each muted shader still burns
its ~100 `update()`/s. That is small, and it keeps unmute instant and preserves held state
(promises, JS globals). If CPU ever matters, mute could later pause the sandbox process;
v1 deliberately does not.

These edits are managed simultaneously by an in-process `sceneManager` guarded by a
`sync.Mutex`/`RWMutex`, with all mutation also emitted through the sinks so the Websocket
sink can stream scene changes.

### 8.2 State caches / latest-value semantics: the chain

Between two adjacent nodes is a tiny mailbox: the latest state the lower node made, and
the frame it was made for, guarded by the orchestrator. Frames are on a fixed grid, one
every 10 ms of the wall clock, and **each frame is made during the one before it**, in one
pass up the scene (`scene/chain.go`):

- At a frame's start the pump sends the top mailbox to the sinks: the frame made during
  the last one. It then applies the scheduled changes due by the next frame (§10.1), sets
  the roomtone for the next frame's time, and starts the bottom shader rendering for it
  (`RENDER`, §7.2: `update()` is called with that frame's time as `current_time`, and the
  output is stamped with it).
- When a shader's output arrives, the orchestrator lays it over the input the shader was
  given, stores it in the shader's out-mailbox, and starts the shader above it. So a change
  anywhere in the scene reaches the top within that one frame, however deep the scene is,
  and every frame sent is stamped with the time it's for, on the grid.
- A shader that's already rendering isn't started again; it keeps the request and renders
  again as soon as it's done. At a frame's start, the shader above one still rendering an
  older frame starts anyway, from what that shader made last: a slow render holds up the
  shaders above it by one frame at most.
- A shader whose renders, with those below it in its chain, wouldn't fit in a frame (7 ms
  of smoothed render time; 5.6 ms to rejoin) is **async**, as PipeWire's async nodes are:
  it starts at every frame's start from what the shader below made last, so it can never
  hold up the chain, at a frame of latency for what's below it. `GET /v1/scene/health`
  shows which shaders are async.
- If a node is muted (bypass), the chain passes its input straight into its out-mailbox (a
  muted shader still renders; its output is dropped). If a node is errored or restarting,
  same, until it's back.

A frame the top didn't make in time isn't sent again: the sinks keep the last one, and the
frame counts as held (`GET /v1/scene/health`, `frames`; the log says so every 5 s while it
happens). On a starved machine frames are held, as with any frame clock; on an idle one,
next to none.

A shader that goes in starts out with its input in its out-mailbox, so the shader above
has something to render from until its first output.

### 8.3 Sandbox lifecycle & pipelined (re)start

The orchestrator holds the ordered node list and, on any mutation (add / delete / reorder /
update / mute / unmute), applies the smallest delta:

1. **Update / script change** — send `SET_SCRIPT` to the affected sandbox.
2. **Spawn / kill / move** — start a new process, stop an unused one, or splice in place.
3. **Re-link mailboxes** — recompute the two boundary neighbours around the changed node,
   briefly bridging during the transition gap.

No global pause: a topology change only re-links the two mailbox boundaries around the
changed node; the rest of the pipeline keeps flowing.

### 8.4 Shutdown & restart semantics

On SIGINT/SIGTERM the orchestrator: stops accepting new connections, stops the roomtone
ticker, SIGTERMs every sandbox (1 s grace, then SIGKILL), sends websocket close frames
and drains the hub, flushes audit lines, exits 0.

The scene is **deliberately not persisted** (§13): an orchestrator restart or a power
failure resets the scene to roomtone only — the lights come back as regular lights, which
is exactly the wanted default. Clients that want a scene restored are expected to do it
via the API.

---

## 9. Sinks

`sinks` are the leaves of the scene. A sink implements:

```go
type Sink interface {
  // Run drives the sink until ctx cancels; it can subscribe to the last state.
  Run(ctx context.Context, ctx <-chan State) error
  Name() string
}
```

The orchestrator fans out each final state to every registered sink. A slow sink (e.g. a
slow network writer) must not stall the pipeline: each sink gets its own buffered channel
and the orchestrator *drops* the oldest in its buffer if the sink is far behind (exactly
the "latest-value" semantics again). Sinks are decoupled from the tick loop so a slow
transmitter back-pressure not stall shaders.

Concrete sinks:

1. **LogSink** — drops to `stdout` in a one-line JSON per state (or a compact list only on
   change); used by tests and `--dry-run`.
2. **WebsocketSink** — a hub singleton at `GET /v1/scene/ws`. **One frame per message:**
   by default the packed binary `STATE` frame (§7.3) so clients decode with the same
   codec; with `?full=json` each message is a text frame of the same object graph shaders
   see (§7.4):
   ```json
   { "initial_time": 1710000000000,
     "lights": [ {"id":1,"channels":{"a":0.060072884,"b":0.13471164,"brightness":0.7,"fidelity":1}} ] }
   ```
   (name-keyed, complete states: every state a sink sees has every light and every channel
   present, defaults filled in by the orchestrator per §7.4 — clients are stateless and
   never re-merge; names come from `GET /v1/lights`.)
   JSON is for humans/debugging; binary is default because it costs less to parse. Slow
   clients get latest-only (drop the oldest). Auth: token as `?access_token=…` on the
   upgrade URL (stripped before any logging); `Upgrader.CheckOrigin` accepts the null
   origin (`file://`) plus any configured origin in dev mode (Section 10.2).
3. **TransmitterSink** — maps the logical state back onto the physical addresses and pushes
   bytes to the transmitter. The transmitter transport/encoding is **unknown**; define the
   mapping here as a `Driver` interface so it can be wired up when the specs arrive:
   ```go
   type Transmitter interface {
     Write(ctx, msg []byte) error   // raw frame; encoding left to driver
   }
   ```
   A `stub` driver logs frames; a future `midi`/`DMX`/custom-USB driver slots in. Only the
   relay comparison logic (`on >= 0.5 → on`) is guaranteed and represented here.
   (Today's radio sink sends Lemtone lights as 0x07 LemtoneUpdate tables of up to 11
   bulbs, with brightness × 1000 as lumens, and relays as 0x40 RelaysUpdate. It is the one
   place values meet a device: out-of-range colours move toward white along their hue until
   the 0x07 word can hold them, and lumens and fidelity clamp.)

Keeping the transmitter behind this thin `Transmitter` interface is deliberate: we do not
have its spec yet, so this seam is where the real driver lands.

---

## 10. HTTP API

All endpoints under `/v1` require a verified Bearer token (§3). Handler mux uses Go 1.22
patterns.

### 10.1 Endpoints

```
GET    /v1/scene            → ordered list of shader descriptors + each's state
DELETE /v1/scene            → remove all shaders except roomtone (restore blank default)
POST   /v1/scene/shader     body: { "type": "js", "script": "…", "position": <pos|null>,
                                    "mask"?: [<light id>…], "muted"?: bool }  → shader obj
GET    /v1/shader/{id}      → shader descriptor
PUT    /v1/shader/{id}      body: { "script": … } | (id=0) roomtone template
DELETE /v1/shader/{id}      → remove (roomtone id=0 → 409)
POST   /v1/shader/{id}/position  body: {"position": <int|"top"|"bottom">}
POST   /v1/shader/{id}/muted     body: {"muted": bool}   (id=0 → 409)
POST   /v1/shader/{id}/eval      body: {"code": "…"} → statement runs in the shader's live sandbox
                                 context; 200 {"ok", "result"|"error"} or 409 no_sandbox/503 busy/504 timeout
GET    /v1/lights           → config lights (id, type, channels)
GET    /v1/scene/ws         → websocket state stream (binary frames)   [sink]
GET    /v1/scene/health     → per-node runtime state (running/error/restarting), uptime
```

**There is no separate roomtone endpoint.** Roomtone is shader `0`, permanent position 0,
accessed through the exact same `/v1/shader/0` routes as every other shader:

- `GET /v1/shader/0` returns the roomtone descriptor with its light-state template in the
  `template` field instead of a `script`.
- `PUT /v1/shader/0` takes the roomtone template body (`{ "lights": { … } }`, a
  merge delta over the running template — Section 4.3) instead of Javascript.
- `POST /v1/shader/0/position` → `409` (position is fixed at 0); `DELETE /v1/shader/0` →
  `409` (never removable).

Each shader descriptor:

```json
{
  "id": 7, "position": 3, "script": "…",
  "state": "running" | "error" | "restarting",
  "muted": false,
  "created_by": "…", "created_at": "…", "modified_by": "…", "modified_at": "…",
  "error": null | {"message": "…"}
}
```

`state` is set by the orchestrator, never the client: `running` = the sandbox is executing
`update()` normally, `error` = it last failed, `restarting` = the orchestrator is swapping
in a replacement process. `muted` is the client-toggleable flag that bypasses the node in
the pipeline (Section 8.1); a muted shader can still report `state: "running"`.

**Rearrange ergonomics (open question #1, answered):** a *per-shader move with an index or
`sentinel`*, exactly as the spec suggests. `position` is an absolute new position (0..N),
or sentinel strings `"top"` (position 0, directly after the roomtone, which always occupies
index 0) / `"bottom"` (end of the list). Moving one node to an index shoves the displaced
rest down; only that node's `position` field changes. An optional `POST /v1/scene/reorder`
taking an ordered `[ids…]` array is a whole-scene convenience some clients may want; not
required for v1.

**Who-created/who-modified** is recorded on every create/update/delete from the verified
`identity` (from the auth verifier) — the audit traceability the spec requires.

**Error conventions:** `4xx` for bad input (`400` bad body), `409` attempt to delete or
reposition roomtone, `401` unauthenticated, `403` (unused for now), `5xx` internal
failure; bodies `{"error": "…"}` and a machine `code` if needed.

**Scheduled requests.** Any mutating scene route (and `POST /v1/shader/{id}/eval`) accepts
an `X-Arclamp-Schedule` header — an RFC 3339 timestamp or integer milliseconds since the
Unix epoch (UTC). With a future time the request is
validated on arrival (bad bodies, unknown lights, and compile failures still fast-fail
with their normal `4xx`), queued, and answered `202 {"id", "scheduled_at", "frame_at"}`; a
time at or in the past schedules nothing — the request applies inline with its usual
response. Which shader a request names is checked when it applies, not on arrival, so a
change can be scheduled for a shader a scheduled create will make: that create's `202`
also has the new shader's `shader_id`, and what's scheduled for it in the same frame lands
after it, in arrival order. Times normalize to UTC and truncate to milliseconds. **A scheduled change is in
its frame: the first frame at or after its due time** (`frame_at`; the frame after that if
the request arrived too late to make it). The pump applies every change due by a frame at
the start of the chain that makes that frame (§8.2), which is up to 10 ms *before* the due
time, in arrival order and in one transaction: the frame shows the whole batch, no frame
shows part of it, and a change due at T+5 ms is in the frame sent at T+10 exactly as if it
had been made long before. A create starts its shader's sandbox, runs the script's setup
and a few warm-up renders on arrival, before the `202`; at its frame the shader only goes
in, and renders in that frame's chain like any other (write-time validation, below). An
unscheduled change lands in the first chain that starts after it. A scheduled eval can't
join the transaction (evals run in the shader's own sandbox process), but it's in its frame
too: taken at the same chain start, written to the sandbox just ahead of that frame's
RENDER, and run by the sandbox before it renders the frame (it numbers what it reads, so
an EVAL read before a RENDER runs before it). The frame's render sees what the eval set,
beside the frame's scene changes; co-scheduled evals run one after another, in arrival
order. A shader busy with an earlier frame runs it before its next render; one that isn't
rendering (erroring, restarting) gets it within a couple of frames. Failure modes: identity
is captured at
schedule time and the job fires even if the token is revoked later; a job that fails at fire
time (e.g. its shader was deleted meanwhile) has no HTTP response to answer with, so it lands
in the audit log (success) and server log (failure); the queue is in-memory (a restart drops
pending jobs) and bounded at 1024 jobs / 24 h horizon (`429 schedule_full`, `400 bad_schedule`).

**Emplacing.** Any request that takes `X-Arclamp-Schedule` may also name itself,
`X-Arclamp-Schedule-Id: <id>` (the sender's own, one per request: 1–128 of `A–Z a–z 0–9 . _ : ~ -`),
and name a request it takes the place of, `X-Arclamp-Schedule-Emplace: <id>`. Ids are per
token: one token can't name, or emplace, another's. The request it emplaces is dropped if
it's still queued (a create's prepared shader released), and that id is tombstoned: a request
naming it that arrives later, scheduled or not, is refused (`409 superseded`). Then the
request is handled as any other, at its own time: queued, or inline if that time has passed
or it has none. So however the two race (the one replaced still queued, fired already, or not
arrived yet), the scene ends as the replacement leaves it: queued, it lands in the other's
place; fired, it overwrites it; not here yet, the other is refused when it comes. An emplace
stands even when its own request turns out superseded, so a chain (each request emplacing the
one before) ends at its newest whatever order its links arrive in; to undo a replacement,
emplace it with the original's content again. A request refused before its emplace is made
changes nothing: a bad header (`400 bad_schedule`; a request can't emplace itself), an id
already queued (`409 schedule_id_taken`), or a full queue. A request that emplaced is answered
with `X-Arclamp-Schedule-Emplaced: true` if the one it named was still queued, else `false`;
a scheduled one's `202` has its `schedule_id`. Tombstones last the 24 h horizon, at most 4096,
the oldest let go first: one only has to outlast the request it stops, which is in flight when
it's made. Like the queue, they're in memory: after a restart, an emplace of a request from
before finds nothing queued, which is right (the restart dropped it).

**Write-time shader validation.** `POST /v1/scene/shader` and `PUT /v1/shader/{id}`
compile the submitted JS **before accepting** it. For a PUT the orchestrator spawns the
already built sandbox binary in `--check` mode (fresh V8 isolate, `CompileUnboundScript` over
`prelude + script`, exit 0/1 with the `JSError` on the first syntax/compile failure →
`400`, `code: "js_compile"`). A create compiles in the shader's own sandbox instead: the
orchestrator starts it outside the scene, sends `SET_SCRIPT` with no `initial_state`, and
waits for its `LOADED` (§7.2) before the shader goes in. A compile failure is the same
`400 js_compile`, and that sandbox is stopped; a script whose setup throws goes in errored,
as it always has; with no sandbox, or no `LOADED` within 5 s, it goes in anyway, still
starting. Outside the scene the sandbox has no input and the chain doesn't reach it, so
once its setup and a few warm-up renders (which measure what its renders cost, §8.2) have
run, it waits; in the scene it renders in its first frame's chain, instead of the room's
output holding through a cold start (hundreds of ms on the Pi). This deliberately keeps **V8 out of the orchestrator
process**: linking a ~100 MB CGO/V8 runtime into the long-lived control process adds a
second, larger crash surface and slows every build for one convenience. Spawn+compile ≈
30–150 ms per write, fine on an interactive edit path; if it's down the write still
succeeds and the runtime heal path (§5.5) is the backstop. There is no body-size cap;
a frontend may offer a cosmetic `new Function()` pre-check, never the trust boundary.
That is the contract, stated plainly: `--check` rejection is **best-effort and fast-fail**
at the editor; it is *not* the trust boundary — the runtime heal path is the guarantee.

### 10.2 CORS (required for the debug frontend)

The debug frontend (Section 15) loads from `file://`, i.e. origin `null`, so the API
server must answer cross-origin requests. In dev mode (`--dev` or default config):
- `Access-Control-Allow-Origin: *` (configurable allowlist when locked down);
- `Access-Control-Allow-Headers: Authorization, Content-Type, X-Arclamp-Schedule, X-Arclamp-Schedule-Id, X-Arclamp-Schedule-Emplace`;
- `Access-Control-Expose-Headers: X-Arclamp-Schedule-Emplaced`;
- `Access-Control-Allow-Methods: GET, POST, PUT, DELETE, OPTIONS`;
- answer `OPTIONS` preflights with `204` before auth runs.

Authentication is token-based, so a permissive CORS policy costs nothing — an
`Authorization` token is still required for every actual request. The WebsocketSink's
origin check (Section 9) follows the same dev allowlist.

---

## 11. Logging / audit

- `slog` JSON to stdout. Structured keys: `ts`, `level`, `svc`, `action`.
- A dedicated `audit.log` line per mutating request: `{"ts", "user": <identity>, "action":
  "scene.create"|"shader.put"|"shader.move"|"shader.mute"|"shader.unmute"|"shader.eval"|"roomtone.set",
  "shader_id", "from", "to", "code" (eval only)}`. The auth middleware injects the identity into the
  `context`; handlers' mutating branches write the audit line (so deletion is also
  audited).
- Shader `console.log` is forwarded as `slog` with `shader_id`, prefixed so pipe in a non-JSON
  console view isn't noise. This is where "who did what when" is retrievable.

---

## 12. The two open questions — answers

**Q1 — what should rearrange API calls look like?**

Recommended: a *position* endpoint on the shader with absolute-or-sentinel value
(`POST /v1/shader/{id}/position`, body `{"position": 2|"top"|"bottom"}`). This is simple,
composable, and matches "the ability to pick a new index (shoving others out) or a
sentinel top/bottom index value." Shader IDs are stable and independent of order; the
position field on the shader reflects current order. Optional convenience `POST
/v1/scene/reorder` with an ordered id array for whole-scene patch-up is listed as a v2
nice-to-have. (Chosen because it keeps "move one shader" a quick, single-URI operation, and
no other endpoint changes.)

**Q2 — how fast/cheap is a sandbox deploy?**

- **Cold spawn** (new process, new isolate, script compile) ≈ 30–300 ms. That flat cost is
  too heavy to pay for *every* edit if you want an interactive feel, but fine for crash
  recovery.
- **Hot reload** (reuse process/isolate, just recompile the script) ≈ sub-ms to few-ms, done
  on the live context with `CompileUnboundScript`. This is the path used for ordinary
  updates.

Therefore: **long-living sandboxes with in-place script reload** is the primary model (it
also preserves each shader's held promises and JS globals), and process respawn is reserved
for crashes, unresponsive (`TerminateExecution`), and fatal errors, with a runtime-`bypass`
fallback so the lights stay alive. This is strictly better than throwaway-per-edit given our
costs, and cheaper than recompiling from scratch. (User-initiated muting is the separate
`muted` flag — Section 8.1.)

---

## 13. Non-goals / deferrals

- Advanced per-user authorization beyond authenticate-everyone-scope (spec: no).
- Transmitter actual encoding: stub only until specs.
- Window sync across sandboxes: speculative shaders that would miss ticks are out of scope.
- Panels/gnome daemon UI: HTTP API is the surface.
- **Scene persistence: none, by design.** Restart or power failure = roomtone only —
  "regular lights"; clients restore scenes (§8.4). No `scene.json`, no reload.
- **Shader library imports deferred.** The spec's "import libraries, the works" is out of
  v1; the injected prelude (§5.6) is the seam where a future module loader hangs.

---

## 14. Suggested build order (verified)

1. **State + codecs**: `state` types, pack/unpack; golden-byte unit tests, plus a small Go
   test that round-trips a sample through the same bytes the debug frontend's WS decoder
   reads (§15.2).
2. **Sandbox runtime**: v8go isolate + prelude (§5.6) + tick loop + timers/fetch bridge +
   watchdog + `--check` mode; test with a sine shader via `update(prev)`.
3. **Orchestrator core**: scene/shaders model, mailboxes, roomtone, spawn/reload/heal,
   mute, shutdown (§8.4).
4. **HTTP API**: shader endpoints (roomtone = shader/0), write-time validation, CORS,
   scene ops.
5. **Auth**: verifier + service-token CLI (§3.2), RC introspection w/ cache (§3.3);
   gate `/v1`.
6. **Sinks**: log → websocket (query-token auth, binary + `?full=json`) → transmitter stub.
7. **Debug frontend** (`tools/debug.html`) — exercises every API verb and the WS stream.
8. **Hardening**: STATUS heartbeats (§5.2), restart/backoff, health endpoint.
9. **Audit logs** wired throughout.

A good **smoke test**: cold-start server, `POST` a tiny shader that brightens one lamp over
2 s, verify `/v1/scenes` shows it running and `/v1/scene/ws` frames e2e; then `DELETE` it
and see roomtone reassert as default. Drive the same flow through `tools/debug.html`
(Section 15) to prove the frontend, CORS, query-token auth, and the WS stream all work
together.

---

## 15. Debug frontend — `tools/debug.html`

A single-file, zero-dependency development/testing frontend. Intent:

- open the file directly in a browser (`file://`, no webserver);
- send authenticated requests with a pasted service token;
- stream and decode the websocket state output.

It must stay **one HTML file with one `<script>`**: no build step, no framework, no npm,
no imports. Vanilla `fetch` + native `WebSocket` + `DataView`. If it can't live in one
file, it's violating its own constraint.

### 15.1 Layout

A single page, top to bottom:

1. **Connection bar** — text inputs for server URL (default `http://localhost:8080`) and
   service token; a "Connect / load" button that runs the initial `GET /v1/scene` and
   `GET /v1/lights` and remembers both fields in `localStorage` (except never persist the
   token by default; a "remember token" checkbox opts in).
2. **Scene** — an ordered, editable list of shader rows, roomtone first (id `0`).
3. **Lights** — a read-only table from `GET /v1/lights` (id, type, channels).
4. **Stream** — a "Start stream" button opening the websocket, plus a live table of the
   decoded light state.

### 15.2 Behaviors

Every action is one `fetch` with `Authorization: Bearer <token>`; failures surface inline
as the parsed `{"error": …}` body (and are never silent).

- **Scene rows** — each row shows `id`, `position`, `state`, a `muted` indicator, author,
  and buttons:
  - *Edit* — loads the shader's `script` into the textarea and switches the row to save
    mode → `PUT /v1/shader/{id}`.
  - *Mute / Unmute* — a toggle reflecting the `muted` flag → `POST /v1/shader/{id}/muted`
    with `{"muted": …}` (disabled for roomtone id `0`).
  - *Delete* → `DELETE /v1/shader/{id}` (row for id=0 shows a button but disabled with a
    "roomtone" tooltip).
  - *Move* — a small select: `top` / `bottom` / an index → `POST /v1/shader/{id}/position`.
- **New shader** — textarea for JS plus an optional position; → `POST /v1/scene/shader`.
- **Roomtone (row 0)** — a per-light channel-slider form prefilled from the running
   template; Apply `PUT /v1/shader/0` with the `{ "lights": { … } }` delta, which the
   server merges into the running template (§4.3) — only what you changed moves.
- **Stream** — `new WebSocket(ws(s)://host/v1/scene/ws?access_token=<token>)`. On
   `onmessage`, if `event.data` is a `Blob`, `arrayBuffer()` it and decode the §7.3
   binary yourself (`DataView`: `initial_time` i64, per light `id`, `chan_mask`,
   values), using the channel order from `GET /v1/lights` to render name-keyed rows.
   Trading that for a `?full=json` toggle keeps the page dead simple: JSON text frames
   need zero decoding. Render a table of light id → channel values, updating in place;
   optionally colour cells that changed since the previous frame.

The page stays deliberately dumb: it re-fetches the scene after each mutation rather than
tracking server state, and makes no attempt to be a full editor or composer.

### 15.3 Testing the frontend (alongside the automated tests)

The Go test suite covers the API, codecs, and websocket sink; the frontend is verified by
hand-driving it against a running server (a `curl` script can assert the same, but the
page is the real target). A minimal manual checklist:

1. Open `tools/debug.html` via `file://`; CORS must allow the page to reach a running
   server on `localhost:8080` (preflight OPTIONS handled — see §10.2).
2. Paste a service token (minted with `arclamp token mint localdev`, §3.2); Connect loads
   `/v1/scene` (shows roomtone at position 0) and `/v1/lights`.
3. `POST` a shader via the page's New form; it appears in the scene at the requested
   position; `GET /v1/scene` reflects it.
4. Edit (PUT) its script and confirm the descriptor's `modified_by`/`modified_at` change.
5. Move it with `top`/`bottom`/index and confirm ordering.
6. Set roomtone via the page; confirm `/v1/shader/0` holds the template and the lights
   fall back to it after `DELETE`ing the shader.
7. Mute a shader via the toggle; confirm its `muted` flips to `true` (`state` stays
   `running`) and the pipeline bypasses it; unmute restores it.
8. Start the stream; confirm frames decode to a light-state table and update per tick;
   kill the server and confirm the page errors visibly rather than hanging.

Step 8 is the one test that specifically exercises the WS query-token auth and the packed
binary decode path end to end.

---

## Operational notes

- **v8 cross-threading:** all V8 calls run on the sandbox's single goroutine; timer and
  network results arrive from Go workers via channels. Call `PerformMicrotaskCheckpoint()`
  after each `update()` and after delivering anything from the Go side.
- **Log aggregation:** the orchestrator merges every sandbox's `console.log` and stderr into
  one structured stream tagged with `shader_id`, so headless runs and restarts stay
  debuggable from one place.
- **`fetch` bridge:** one HTTP request per call (method, URL, headers, and a body or an
  upload stream), and aborting (the platform layer's `AbortSignal`); redirects and the
  rest of the fetch algorithm run in the platform layer. Both bodies stream with
  backpressure (§5.3), connecting and the headers time out after 30 s and TCP keepalives
  catch a dead connection mid-body (abort via a signal for explicit cancellation); TLS
  verification is always on — there is no `insecure` flag unless explicitly configured.

---

## Pinned dependencies

Confirmed library versions (today: 2026-08-25, go1.24.4, linux/arm64):

- v8go: v0.34.0 (pin; newest tested arm64-prebuilt)
- gorilla/websocket: v1.5.3 (v1.5.1 latest released at check)
- jwt: github.com/golang-jwt/jwt/v5 (only if/when the service token is going to be a JWT)
- OIDC: github.com/coreos/go-oidc/v3 (only if RC ever issues JWTs)
- No other heavyweight app deps.

`[CONFIRM]` items before wiring live: RC OAuth introspection endpoint URL / auth used
(the Recurse Center developer OAuth docs are behind login; capture the endpoint + the opaque
token validation flow there). Choose the service-token validator (compare-table vs JWT)
and the transmitter transport when those arrive.