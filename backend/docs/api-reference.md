# arclamp HTTP API — Reference

The arclamp orchestrator (`cmd/arclamp`) exposes a JSON API for scene management,
token administration, and a live state stream. All endpoints live under `/v1` and require
bearer-token authentication unless noted.

- Base URL: `http://<host>:<port>` (flag `-addr`, default `:8080`)
- Media type: `application/json` (`Content-Type` set on every JSON response; `204` responses carry no body)
- Field style: `snake_case`
- Versioning: path-prefix `/v1`; the WebSocket binary payload carries its own `format_rev` magic

---

## 1. Authentication

Every endpoint except CORS preflight requires a bearer token.

```
Authorization: Bearer arclamp-<tag>-<43 base64url chars>
```

| Failure | Status | Code |
|---|---|---|
| Missing header / empty token | `401` | `unauthorized` |
| Unknown, expired, revoked, or tampered token | `401` | `unauthorized` |
| Auth provider outage (fail closed) | `503` | `service` |

Permission model: a token's `permissions` list is checked per endpoint family. An **empty
permissions list is full access** (bootstrap CLI tokens; the `--dev-token` identity carries `["mint"]` — equivalent in practice). The only permission currently
enforced is `mint`, required for all token-management endpoints (`GET|POST /v1/tokens`,
`DELETE /v1/tokens/{id}`); a caller without it gets `403 forbidden` ("requires mint
permission").

The WebSocket endpoint and the event streams (§6) accept the token either via the
`Authorization` header or the `?access_token=` query parameter (query param wins; it is
stripped before upgrade) — a browser's `WebSocket` and `EventSource` can't set headers.

---

## 2. CORS

Configured via `auth.json` → `cors_allowed_origins` (default/absent = permissive).

| Mode | `Access-Control-Allow-Origin` |
|---|---|
| Allowlist empty (dev) | `*` |
| Origin matches allowlist | echoes the request Origin |
| Origin not allowed | header absent (browser blocks) |

- Allowed methods: `GET, POST, PUT, DELETE, OPTIONS`
- Allowed headers: `Authorization, Content-Type`
- `OPTIONS` preflight → `204 No Content` without invoking the handler
- The same origin policy gates the WebSocket upgrade

---

## 3. Common definitions

### 3.1 Error body

```json
{ "error": "human-readable message", "code": "machine_code" }
```

`code` values: see §7.

### 3.2 ShaderDescriptor — one scene node

Returned by `GET /v1/scene`, `GET|PUT /v1/shader/{id}`, `POST /v1/scene/shader`, and in
`POST /v1/scene/batch`'s response.
Scene order is significant: node at `position` renders after node at `position - 1`; the
roomtone is always `id: 0`, `position: 0`. `type` discriminates node kind and is always
present; contents key off it (`script` for `"js"`, `template` for `"roomtone"`). Only
`"js"` is creatable through the API — the roomtone exists from boot, `type` is immutable
(change type = delete + recreate).

| Field | Type | Always? | Notes |
|---|---|---|---|
| `id` | int64 | yes | 0 = roomtone |
| `type` | string | yes | `"roomtone"` (id 0) \| `"js"` (user shaders) |
| `position` | int | yes | 0-based scene index; 0 = roomtone |
| `script` | string | shaders | omitted on roomtone |
| `script_hash` | string | shaders | sha256 of `script`, hex: tells a client the script changed without sending it (scene events leave `script` out) |
| `template` | object | roomtone | `{"lights": {<light_id>: {<channel>: <number>}}}`; omitted on shaders |
| `state` | string | yes | `running` \| `error` \| `restarting` |
| `muted` | bool | yes | |
| `mask` | int[] | shaders, when set | light ids this shader may not change: on them its output is its input (`POST /v1/shader/{id}/mask`, or set at create); sorted; omitted when empty |
| `changing` | int[] | shaders, when any | light ids this shader is trying to change: where its output differed from its input within the last second, **before** its `mask` or mute. Subtract the mask (everything, if muted) for what it actually changes. Sorted; omitted when none |
| `error` | string | only in `error` state | omitted otherwise |
| `ports` | array | shaders | `[{proto, host, port, multicast?}]` — sockets currently held by the sandbox; omitted when empty |
| `respawns` | int | shaders | live process restarts; `-1` on roomtone (no sandbox) |
| `created_by` | string | yes | `"system"` for roomtone |
| `created_at` | string | yes | RFC 3339 UTC |
| `modified_by` | string | yes | |
| `modified_at` | string | yes | RFC 3339 UTC |

Example:

```json
[
  {
    "id": 0,
    "type": "roomtone",
    "position": 0,
    "template": { "lights": { "1": { "a": 0.060072884, "b": 0.13471164, "brightness": 0.7, "fidelity": 1 }, "64": { "on": 0 } } },
    "state": "running",
    "muted": false,
    "respawns": -1,
    "created_by": "system",
    "created_at": "2026-08-28T10:00:00Z",
    "modified_by": "system",
    "modified_at": "2026-08-28T10:00:00Z"
  },
  {
    "id": 1,
    "type": "js",
    "position": 1,
    "script": "function update(state) { ... }",
    "state": "running",
    "muted": false,
    "mask": [64],
    "changing": [1, 2, 3],
    "ports": [ { "proto": "udp", "host": "0.0.0.0", "port": 41234 } ],
    "respawns": 0,
    "created_by": "alice",
    "created_at": "2026-08-28T10:05:00Z",
    "modified_by": "alice",
    "modified_at": "2026-08-28T10:05:00Z"
  }
]
```

### 3.3 HealthNode — per-node runtime status

| Field | Type | Notes |
|---|---|---|
| `id` | int64 | |
| `state` | string | `running` \| `error` \| `restarting` |
| `muted` | bool | |
| `error` | string | omitted when clean |
| `uptime_s` | uint64 | seconds since last STATUS; omitted on roomtone |
| `respawns` | int64 | `-1` on roomtone |

### 3.4 RadioHealth — per base-station stats

| Field | Type |
|---|---|
| `name` | string |
| `connected` | bool |
| `port` | string (omitted when disconnected) |
| `channel` | uint8 |
| `rate` | uint8 |
| `pps` | float64 |
| `drain` | float64 |
| `qdepth` | uint16 |
| `tx_total` | uint32 |
| `dropped` | uint32 |
| `tx_err` | uint32 |
| `tx_fail` | uint32 |
| `lat_avg_us` | uint32 |
| `lat_max_us` | uint32 |

### 3.5 PublicEntry — token registry entry (no secrets)

Secrets are never exposed: `sha256` and integrity fields are stripped server-side.

| Field | Type | Notes |
|---|---|---|
| `id` | string | 12 hex chars; stable public handle |
| `name` | string | |
| `permissions` | string[] | omitted when empty |
| `tags` | string[] | omitted when empty |
| `created_at` | string | RFC 3339 |
| `expires_at` | string | RFC 3339; **omitted** when never expires |
| `minted_by` | string | omitted when minted by bootstrap/dev token |
| `minted_at` | string | RFC 3339 |
| `revoked_at` | string | RFC 3339; omitted when active |

Array order is unspecified (map iteration).

### 3.6 LogLine — one thing a shader logged

| Field | Type | Notes |
|---|---|---|
| `seq` | uint64 | counts up from 1 for the life of the shader |
| `ts` | string | RFC 3339 UTC, to the millisecond |
| `level` | string | `log` \| `warn` \| `error` — `console.log`, `.warn`, `.error`; an error the shader threw is `error` too |
| `text` | string | as logged (the prelude's `[warn] ` / `[error] ` tag taken off) |

---

## 4. Endpoints

### 4.1 Scene

#### GET `/v1/scene`

Returns every node as `ShaderDescriptor[]` in scene order (roomtone first).

| Status | Body |
|---|---|
| `200` | `[ShaderDescriptor]` (§3.2) |

#### GET `/v1/scene/events`

Event stream (§6) of the scene: a `snapshot` to start, then a `shader` event for each
shader that's added or changes (`state`, `muted`, `mask`, `changing`, `position`, its
script, …) and a `removed` event for each one deleted.

| Event | `data` |
|---|---|
| `snapshot` | `[ShaderDescriptor]`, in scene order, **without** `script` (`script_hash` says which) |
| `shader` | one `ShaderDescriptor`, without `script`; the roomtone's too, when its template changes |
| `removed` | `{ "id": <shader id> }` |

The scene is compared every 100 ms while anyone's subscribed, so `changing` moves on
about ten times a second at most. A move shifts several shaders' `position`s: one `shader`
event each. A batch (`POST /v1/scene/batch`) is never seen partway: the events for all of
its changes come from the same comparison, one after another (along with any other change
made within the same 100 ms).

#### DELETE `/v1/scene`

Removes **every** non-room shader. Roomtone survives. No body.

| Status | Body |
|---|---|
| `204` | — |

#### POST `/v1/scene/shader`

Create a shader at an insertion position, optionally masked or muted from the start.

Request:

```json
{
  "type": "js",
  "script": "function update(state) { ... }",
  "position": "bottom",
  "mask": [64, 65],
  "muted": false
}
```

| Field | Type | Required | Notes |
|---|---|---|---|
| `type` | string | yes | `"js"` only (the only creatable type today; anything else → `400 bad_type`) |
| `script` | string | yes | compiled by the sandbox (`--check`) before acceptance |
| `position` | `int` \| `"top"` \| `"bottom"` \| `{"after": <id>}` \| `{"before": <id>}` \| `null` | no | default `"bottom"` |
| `mask` | int[] | no | light ids the shader may not change, as `POST /v1/shader/{id}/mask` takes them; default none (`[]` and `null` are none too) |
| `muted` | bool | no | start muted, as `POST /v1/shader/{id}/muted`; default `false` |

Position semantics, in render order. Shaders render in scene order, `position` 1 first, each
taking the output of the one before it as its input, so a shader overrides every shader
before it wherever it changes a light.

- `"top"` inserts at index 1, immediately after the roomtone: it renders first, and every
  other shader overrides it. `"bottom"`, `null`, and any unrecognized string append at the
  end: it renders last, and overrides the rest. Integers are clamped to `[1, len(scene)]`
  (0 behaves as 1).
- `{"after": <id>}` puts it right after shader `<id>`: it renders next, takes that shader's
  output as its input, and overrides it. `{"after": 0}` is `"top"`.
- `{"before": <id>}` puts it right before shader `<id>`, which then renders next, takes this
  one's output, and overrides it. Nothing goes before the roomtone (`{"before": 0}` is
  `400`).
- An anchor that isn't in the scene is `404 not_found` (`no such shader 9 to put it
  after`). An object that's anything but one `after` or one `before` is `400 bad_body`,
  unlike an unrecognized string: it's an anchor gone wrong, and the bottom would be the
  worst guess. In a batch (`POST /v1/scene/batch`), `<id>` can also be the `ref` of a
  `create` earlier in it.

`mask` and `muted` are in place before the shader's sandbox starts, so its very first frame
honors them. Creating it and then masking or muting it leaves a moment, between the
requests, when it can change lights it shouldn't. The returned descriptor shows both. An
arclamp from before these fields ignores them, as it does any field it doesn't know, and
creates the shader unmasked and unmuted: check `mask` and `muted` in the response.

| Status | Body |
|---|---|
| `201` | `ShaderDescriptor` of the new node |
| `400` | `bad_type` — `type` missing or not `"js"` |
| `400` | `js_compile` — script failed sandbox compile |
| `400` | `bad_body` — malformed JSON, `mask` names a light that doesn't exist, or a bad `position` (above) |
| `404` | `not_found` — `position`'s anchor isn't in the scene |
| `413` | `too_large` — body > 256 KiB |
| `500` | `internal` |

#### POST `/v1/scene/batch`

Make several changes to the scene in one step: all of them, or none. Each op is the change
one endpoint makes, and takes that endpoint's body, with `op` saying which and, for an op
on an existing shader, `shader` naming it:

| `op` | Fields | As |
|---|---|---|
| `create` | `type`, `script`, `position`, `mask`, `muted`; and `ref` | `POST /v1/scene/shader`. `ref` (optional, any non-empty string) names the new shader for later ops in the batch |
| `script` | `shader`, `script` | `PUT /v1/shader/{id}` with a script |
| `delete` | `shader` | `DELETE /v1/shader/{id}` |
| `move` | `shader`, `position` | `POST /v1/shader/{id}/position` |
| `mask` | `shader`, `mask` | `POST /v1/shader/{id}/mask` |
| `muted` | `shader`, `muted` | `POST /v1/shader/{id}/muted` |
| `roomtone` | `lights` | `PUT /v1/shader/0`: merged into the room tone's template |

`shader`, and the shader in a `position`'s `after` or `before`, is a shader id (a number),
or the `ref` (a string) of a `create` earlier in the same batch. Fields an op doesn't use
are ignored, as every endpoint ignores fields it doesn't know.

Request:

```json
{
  "ops": [
    { "op": "create", "ref": "glow", "type": "js", "script": "function update(state) { ... }",
      "position": { "after": 3 }, "mask": [64], "muted": false },
    { "op": "move", "shader": 5, "position": { "after": "glow" } },
    { "op": "muted", "shader": 2, "muted": true },
    { "op": "delete", "shader": 4 },
    { "op": "roomtone", "lights": { "1": { "brightness": 0.5 } } }
  ]
}
```

**All or nothing, in one step.** Every op is checked before any is made: first as its
endpoint checks its body (every script is compiled, each distinct one once), then against
the scene as the ops before it would leave it: the shader it names is there, and wasn't
deleted by an earlier op; a `ref` names an earlier `create`; an anchor is there. Only if
every op passes are they all made, in order, under one hold of the scene lock, so between
two ticks of the pump (every 10 ms), with the pipeline rewired once at the end. Nothing
that reads the scene sees it partway through a batch: not the pump (which shaders are
bridged, the room tone, what goes to the lights), `GET /v1/scene`, or the scene events.
A reorder never shows half done, and a shader is never unmuted before its mask is set,
whatever order the ops are in.

What the lights show still settles over the next frames, as after any single change: each
shader renders asynchronously against its latest input, so for a frame or so some shaders
may have rendered against the scene before the batch. A batch makes the scene change in one
step, not the light output frame-perfect.

Response `200`:

```json
{
  "batch": "3f9a1c2b7d4e",
  "results": [
    { "op": "create", "id": 7, "ref": "glow" },
    { "op": "move", "id": 5, "from": 1, "to": 4 },
    { "op": "muted", "id": 2 },
    { "op": "delete", "id": 4 },
    { "op": "roomtone", "id": 0 }
  ],
  "shaders": [ "ShaderDescriptor", "…" ],
  "removed": [4]
}
```

| Field | Notes |
|---|---|
| `batch` | the batch's id, also on its audit lines (§8) |
| `results` | one per op, in order: `op`; `id`, the shader it acted on (a `create`'s new shader; `0` for `roomtone`); `ref`, for a `create` that has one; `from` and `to`, a `move`'s position before and after |
| `shaders` | the `ShaderDescriptor` (§3.2) of every shader the batch changed, in scene order, as it left them (taken in the same step): those its ops acted on (the roomtone for `roomtone`), and those whose `position` shifted. A shader not listed is as it was. |
| `removed` | the ids it deleted |

A refused batch changes nothing and audits nothing. Its error names the op that was
refused (counting from 0) in `op` and before the message, with the status and code its
endpoint answers with:

```json
{ "error": "op 3: no such shader 4 (op 1 deleted it)", "code": "not_found", "op": 3 }
```

| Status | Body |
|---|---|
| `200` | as above |
| `400` | `bad_body` — malformed JSON or no `ops`; an op with an unknown `op`, a required field missing (`shader`, `mask`, `muted`), a bad `mask` or `position`, a `ref` no earlier `create` has or one already taken, or a shader placed before the roomtone or by itself · `bad_type` · `js_compile` · `bad_template` |
| `404` | `not_found` — an op's `shader`, or its anchor, isn't in the scene by then |
| `409` | `roomtone` — an op other than `roomtone` on id 0, with its endpoint's message (`script`: "roomtone has no script") |
| `413` | `too_large` — body > 4 MiB, a script in it > 256 KiB, or more than 1000 ops |

The body cap is 4 MiB, not 256 KiB as for other requests, since a batch carries several
scripts; each script in it is held to 256 KiB, as when sent on its own. A batch has at most
1000 ops: they're all checked and made under the scene lock. Scripts are compiled one after
another before the scene is touched, so a batch of new scripts takes about as long as
their creates would.

Every single-change endpoint makes its change this way too, as a batch of one op.

#### GET `/v1/scene/health`

Runtime status plus radio telemetry; the introspection endpoint.

| Status | Body |
|---|---|
| `200` | `{ "nodes": [HealthNode], "radios": [RadioHealth], "dry_run": bool }` |

`dry_run: true` (simulation mode) → `radios` is always `[]`.

#### GET `/v1/scene/health/events`

Event stream (§6) of the health: a `health` event with `GET /v1/scene/health`'s body to
start, and again each time it's different (compared once a second; with radios, their
counters make that most seconds).

#### GET `/v1/scene/ws`

WebSocket upgrade — live scene state stream, optionally with what each shader touched in
each frame (`?include=`). See §5.

### 4.2 Shaders

`{id}` is an integer; non-numeric ids are `404` (never aliased to the roomtone).

#### GET `/v1/shader/{id}`

| Status | Body |
|---|---|
| `200` | `ShaderDescriptor` |
| `404` | `not_found` — "no such shader" |

#### PUT `/v1/shader/{id}`

Two modes, selected by `id`:

**`id > 0` — replace script.** The previous script becomes the last-known-good (rollback
budget); the new one runs immediately.

Request:

```json
{ "script": "function update(state) { ... }" }
```

| Status | Body |
|---|---|
| `200` | updated `ShaderDescriptor` |
| `400` | `js_compile` |
| `404` | `not_found` |
| `413` | `too_large` |

**`id == 0` — merge roomtone template.** The body is a **delta** (merge) over the running
template: only named lights/channels change; an empty or light-less body changes nothing.
There is no wildcard key — every light must be named.

Request:

```json
{ "lights": { "1": { "a": 0.074312, "b": 0.153260, "brightness": 0.5 } } }
```

Values are numbers (float32), stored as given: out-of-range values are allowed, since only
the radio sink maps values onto a device. Channel names must exist on the light. A boot
starts every Lemtone light at exactly 3000 K, brightness 0.7 (700 lm), fidelity 1 (`a` 0.0600728851,
`b` 0.134711643), and the relay-switched old bulbs off (`on` 0).

| Status | Body |
|---|---|
| `200` | roomtone `ShaderDescriptor` (with current `template`) |
| `400` | `bad_template` — unknown light id or channel name; `bad_body` — malformed JSON, or a value that isn't a number (including `null`) |

#### DELETE `/v1/shader/{id}`

| Status | Body |
|---|---|
| `204` | — |
| `404` | `not_found` |
| `409` | `roomtone` — id 0 cannot be deleted |

#### POST `/v1/shader/{id}/position`

Move a shader to an absolute position, or right after or right before another shader.
Request/`position` rules as in §4.1 create (an integer is clamped to `[1, len(scene) - 1]`).

```json
{ "position": 2 }
```

```json
{ "position": { "after": 5 } }
```

| Status | Body |
|---|---|
| `204` | — |
| `400` | `bad_body` — a bad `position`, or one that puts it before the roomtone or by itself |
| `404` | `not_found` — "no such shader", or `position`'s anchor isn't in the scene |
| `409` | `roomtone` — "roomtone position is fixed" |

#### POST `/v1/shader/{id}/muted`

Mute/unmute a shader (pauses its output, as if masked from every light; it keeps
executing, and its `changing` still reports what it's trying to change).

Request:

```json
{ "muted": true }
```

| Status | Body |
|---|---|
| `204` | — |
| `400` | `bad_body` — `muted` missing (field is required) |
| `404` | `not_found` |
| `409` | `roomtone` — "roomtone cannot be muted" |

#### POST `/v1/shader/{id}/mask`

Set the lights a shader may not change, replacing its whole mask. On a masked light the
shader's output is discarded and its input passes through, as if it were muted for just
that light; it keeps executing, and the light is still in its `changing` while it's
trying to change it. `[]` clears the mask.

Request:

```json
{ "mask": [64, 65] }
```

| Status | Body |
|---|---|
| `204` | — |
| `400` | `bad_body` — `mask` missing (field is required), or names a light that doesn't exist |
| `404` | `not_found` |
| `409` | `roomtone` — "roomtone cannot be masked" |

#### POST `/v1/shader/{id}/eval`

Run a JS statement in the shader's **live** sandbox context — the same globals its
`update()` runs against. The stored script is untouched; the effects are in-memory only
and vanish on the next sandbox respawn or reload. Each request is one top-level
statement group (`RunScript`): `let`/`const` bindings created by an eval persist for
later evals but can be redeclared exactly once per binding. Results render as JSON
where JSON can express them (strings come back quoted), otherwise as V8's own
rendering (`undefined`, function source, BigInts). Execution is bounded by the same
100 ms watchdog as `update()`; a statement that overruns is terminated and the sandbox
respawns.

Request:

```json
{ "code": "counter = 7" }
```

Response — success (always `200`; a JS error is a result, not a transport failure):

```json
{ "ok": true, "result": "7", "truncated": false }
```

Failure inside JS:

```json
{ "ok": false, "error": "RangeError: boom" }
```

Result strings are capped at 64 KiB; longer results are cut and `truncated` is `true`.

| Status | Body |
|---|---|
| `200` | `{ "ok": true, "result": string, "truncated": bool }` or `{ "ok": false, "error": string }` |
| `400` | `bad_body` — `code` missing |
| `404` | `not_found` |
| `409` | `roomtone` — id 0 has no sandbox · `no_sandbox` — shader has no live sandbox (restarting, not yet spawned) |
| `503` | `busy` — the sandbox's eval queue is full |
| `504` | `timeout` — the eval did not answer within 5 s |

Audited as `shader.eval` (the `code` field carries the statement).

#### GET `/v1/shader/{id}/logs`

The shader's latest log lines, oldest first: what it logged with `console.log`, `.warn`
and `.error`, and errors it threw. The last 500 are kept, for the life of the shader.

| Query param | Effect |
|---|---|
| *(absent)* | JSON: `[LogLine]` (§3.6) |
| `follow=1` | event stream (§6): a `log` event for each kept line, then each new line as it's logged (`data` a `LogLine`, `id` its `seq`, so `Last-Event-ID` picks up after it); a `removed` event (`{ "id": <shader id> }`) when the shader's deleted, and the stream ends |

| Status | Body |
|---|---|
| `200` | `[LogLine]`, or the event stream |
| `404` | `not_found` |
| `409` | `roomtone` — id 0 has no sandbox, so no logs |

### 4.3 Lights

#### GET `/v1/lights`

Physical light inventory from the boot config (`lights.json`). Channels are an **ordered
array** — array index is the channel ordinal on the wire (bit position in the packed
state's channel mask).

| Status | Body |
|---|---|
| `200` | `{ "id_width": int, "rails": [Rail], "lights": [ { "id": int, "type": string, "tags": [string], "coords": Coords \| null, "rail": RailSpot \| null, "channels": [string] } ] }` |

`id_width` is `1` or `2` (bytes per light id on the wire); `channels` are the light's
channel names in wire order (the packed format's channel ordinals). `tags` is the light's
static string-tag array (always an array, possibly empty).
`coords` is where the light physically is, or `null` until it has been placed:

```json
{ "mm_x": 8400, "mm_y": 3600, "floor": 5 }
```

`mm_x` / `mm_y` are millimeters from the floor plan's origin (the building's top-left wall
corner; x right, y down) and `floor` is the building floor.

`rails` lists the straight runs of track lights hang on (always an array, possibly empty):

```json
{ "id": "r1", "floor": 5, "from": { "mm_x": 2000, "mm_y": 1500 }, "to": { "mm_x": 9000, "mm_y": 1500 } }
```

A light on a rail has `rail` set to the rail's `id` and how far along it the light hangs,
in millimeters from its `from` end; `null` for a light that isn't on a rail. Its `coords`
are always that spot on the rail, so clients that don't care about rails can ignore them.

```json
{ "id": "r1", "mm_along": 1200 }
```

### 4.4 Tokens

All token endpoints additionally require the `mint` permission (§1). `403 forbidden`
when absent.

#### GET `/v1/tokens`

| Status | Body |
|---|---|
| `200` | `[PublicEntry]` (§3.5) |

#### POST `/v1/tokens`

Mint a token. The plaintext secret is returned **exactly once** — the server only stores
its SHA-256.

Request:

```json
{
  "name": "ci-bot",
  "expires_in_s": 604800,
  "permissions": ["mint"],
  "tags": ["ci"]
}
```

| Field | Type | Required | Notes |
|---|---|---|---|
| `name` | string | yes | must match `^[a-z0-9-]{1,24}$` |
| `expires_in_s` | int64 | no | `0`/absent = permanent; negative = `400` |
| `permissions` | string[] | no | empty = full access |
| `tags` | string[] | no | |

Response (`201 Created`):

```json
{
  "id": "1a2b3c4d5e6f",
  "name": "ci-bot",
  "token": "arclamp-ci-bot-<43 base64url chars>",
  "permissions": ["mint"],
  "tags": ["ci"],
  "expires_at": "2026-09-04T10:00:00Z",   // null when permanent
  "minted_by": "f0e1d2c3b4a5",             // "" for bootstrap/dev-token mints
  "minted_at": "2026-08-28T10:00:00Z"
}
```

| Status | Body |
|---|---|
| `201` | mint response above |
| `400` | `bad_name` — name pattern violation **or** negative expiry |
| `400` | `bad_body` |
| `403` | `forbidden` |
| `413` | `too_large` |

#### DELETE `/v1/tokens/{id}`

Soft-revoke the token **and its entire `minted_by` subtree** (cascade). Entries stay in
the registry (marked `revoked_at`).

| Status | Body |
|---|---|
| `200` | `{ "revoked": ["<id>", ...], "count": int }` — root first, then descendants, depth-first |
| `400` | `bad_id` — empty id |
| `404` | `not_found` — "no such token" |

---

## 5. WebSocket stream — `GET /v1/scene/ws`

Server→client broadcast of the **final scene state** at the pump cadence (100 Hz,
latest-value). The client connection is receive-only: inbound frames are read and
discarded.

| Query param | Effect |
|---|---|
| `full=json` | text frames, JSON object graph (below) |
| *(absent)* | binary frames, packed state (below) |
| `include=` | what each message carries: `frames` (each light's final state), `touched` (what each shader did in that frame, §5.3), or both, comma-separated. **Absent = `frames`**, exactly the stream as it was before `include` existed. Anything else → `400 bad_include`, before the upgrade |

Auth: `Authorization: Bearer …` header or `?access_token=…` (§1). Origin policy = CORS
policy (§2).

Delivery semantics: latest-value with bounded buffering. Per-client buffer is 8 frames;
a slow client's **oldest** frame is dropped rather than back-pressuring the scene.
Write deadline 250 ms per frame; on shutdown the server sends a normal WebSocket close.

### 5.1 JSON frames (`?full=json`) — text messages

Complete state: every light, every channel present (missing = 0).

```json
{
  "initial_time": 1724842800000,
  "lights": [
    { "id": 1, "channels": { "a": 0.060072884, "b": 0.13471164, "brightness": 0.7, "fidelity": 1 } },
    { "id": 64, "channels": { "on": 0 } }
  ]
}
```

`initial_time` is epoch milliseconds; channel values are numbers, as the shaders left them.

### 5.2 Binary frames — packed state

```
u64 LE  initial_time (epoch ms)
u16 LE  light_count
u16 LE  format_rev (must be 1)
-- per light, in config order --
id      u8  (id_width=1) | u16 LE (id_width=2)
u8      chan_mask — bit b set = channel ordinal b present (complete state ⇒ all bits set)
f32 LE ×N  channel values, one per set bit, lowest ordinal first (channel order per GET /v1/lights)
```

### 5.3 Touched section (`include=touched`)

What each shader did to the lights, as of the frame it's sent with: appended to the
frame's message, so the two never drift apart. With `include=touched` alone, the message
is the frame's 12-byte header (its `initial_time`; `light_count` 0) and then the section.

```
u16 LE  shader_count
u16 LE  field_bytes — ceil(lights / 8)
-- per shader, in scene order (position 1 first; the roomtone isn't one) --
u32 LE  shader id
u8      flags — bit 0 = muted; the rest reserved (0)
u8 ×field_bytes  touched — the lights its latest render changed (output ≠ input), before its mask and mute
u8 ×field_bytes  mask — the lights it may not change
```

Bitfields are over the lights in config order (`GET /v1/lights`, as in the frame): bit
`i % 8` of byte `i / 8` is the `i`-th light. A muted shader keeps running, so its touched
bits say what it would do; one in `error` or `restarting` touches nothing. What it actually
changed is `touched & ~mask`, or nothing if muted.

With `full=json`, the section is a `"touched"` array beside `"lights"` (or instead of it,
without `frames`), lights by id:

```json
{ "initial_time": 1724842800000, "touched": [ { "id": 3, "muted": false, "touched": [1, 2], "mask": [64] } ] }
```

---

## 6. Event streams — Server-Sent Events

`GET /v1/scene/events`, `GET /v1/scene/health/events` and `GET /v1/shader/{id}/logs?follow=1`
are [Server-Sent Events](https://html.spec.whatwg.org/multipage/server-sent-events.html)
streams: `Content-Type: text/event-stream`, one-way, plain HTTP (`curl -N` reads them; a
browser's `EventSource` too). Each starts with what it watches as it is now, then sends
each change:

```
id: 42
event: shader
data: {"id":3,"type":"js","position":1,...}

```

- `data` is one line of JSON; `event` names the kind (per endpoint, §4).
- `id` counts up. A client that reconnects with `Last-Event-ID` (an `EventSource` does it
  for you; or `?last_event_id=`) carries on just after it, if it's still kept: for the
  scene, the last 4096 events, for logs the last 500 lines. Further back, or unknown, it
  starts again from the snapshot.
- `: ping` comments keep an idle stream alive (every 15 s).
- A client that falls far behind is disconnected, and resumes the same way.

---

## 7. Errors — status / code table

All error bodies are `{ "error": string, "code": string }` (§3.1).

| Status | Code | Trigger |
|---|---|---|
| `400` | `bad_body` | malformed JSON; missing required field (`muted`, `mask`); `mask` names an unknown light; a bad `position`; a batch op that's malformed, or names a `ref` no earlier `create` has |
| `400` | `js_compile` | script failed sandbox `--check` compile |
| `400` | `bad_template` | roomtone PUT names an unknown light id or channel |
| `400` | `bad_name` | token name fails `^[a-z0-9-]{1,24}$`, or negative expiry |
| `400` | `bad_id` | empty token id path segment |
| `400` | `bad_include` | `/v1/scene/ws?include=` names something other than `frames` and `touched`, or nothing |
| `401` | `unauthorized` | missing / unrecognized token |
| `403` | `forbidden` | action requires `mint` permission |
| `404` | `not_found` | unknown shader / token / non-numeric shader id; a `position`'s anchor |
| `409` | `roomtone` | protected operation on id 0 (delete/position/mute/mask/eval/logs, or a batch op on it) |
| `409` | `no_sandbox` | `POST /eval` on a shader with no live sandbox |
| `413` | `too_large` | request body > 256 KiB; a batch > 4 MiB, a script in it > 256 KiB, or > 1000 ops |
| `500` | `internal` | unexpected server failure |
| `503` | `service` | auth provider unavailable |
| `503` | `busy` | eval queue full |
| `504` | `timeout` | eval did not answer within 5 s |

Limits & resilience notes:

- Request bodies are capped at **256 KiB** (a batch at **4 MiB**, each script in it at 256
  KiB); oversize is rejected (`413`), never truncated
  into a partial decode.
- Script compile check is bounded at **5 s**; a hung/absent check binary is treated as a
  best-effort accept — the runtime watchdog, not the pre-check, is the trust boundary.
- Positions: integers are clamped; `0` behaves as `"top"`; an object must be one `after`
  or one `before` anchor; unrecognized strings behave
  as `"bottom"`.

---

## 8. Audit log

Every mutating request appends one JSON line per action to the audit destination
(`-audit` flag; default `audit.log`, empty = stdout).

```json
{ "ts": "2026-08-28T10:05:00Z", "user": "alice (token 1a2b3c4d5e6f)", "action": "shader.move", "shader_id": 3, "from": "1", "to": "2" }
```

| Field | Type | Notes |
|---|---|---|
| `ts` | string | RFC 3339 UTC |
| `user` | string | `"<name> (token <id>)"` for registry-token callers; the dev token has no id, so it logs as `"dev ()"` |
| `action` | string | see below |
| `shader_id` | int64 | scene/shader actions |
| `from`, `to` | string | `shader.move` only |
| `lights` | int | `shader.mask` only: how many lights the new mask names |
| `token_id` | string | `token.mint` / `token.revoke` |
| `target` | string | `token.mint` (the new token's name) |
| `code` | string | `shader.eval` (the statement that ran) |
| `batch` | string | the id of the batch (`POST /v1/scene/batch`) the action was part of |

Actions: `scene.delete`, `scene.create`, `shader.put`, `shader.delete`, `shader.move`,
`shader.mute`, `shader.unmute`, `shader.mask`, `shader.eval`,
`roomtone.set` (only when the body names ≥ 1 light),
`token.mint`, `token.revoke` (one line **per** revoked id, cascaded descendants
included). A create with a non-empty `mask` or `muted: true` logs `scene.create`, then
`shader.mask` and `shader.mute` for them, as if they'd been set just after. A batch logs,
for each op in order, the lines its endpoint would, each with the batch's `batch` id; a
refused batch logs nothing.

---

## 9. Examples

```bash
# List scene
curl -H "Authorization: Bearer $TOKEN" http://localhost:8080/v1/scene

# Create a shader at the top of the stack
curl -X POST -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"type":"js","script":"function update(s){ return s; }","position":"top"}' \
  http://localhost:8080/v1/scene/shader

# Merge roomtone (delta: only light 1's brightness is touched)
curl -X PUT -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"lights":{"1":{"brightness":1}}}' http://localhost:8080/v1/shader/0

# Mute shader 2
curl -X POST -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"muted":true}' http://localhost:8080/v1/shader/2/muted

# In one step: create a shader masked from light 64 right after shader 3, move shader 5
# right after it, and mute shader 2
curl -X POST -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"ops":[{"op":"create","ref":"new","type":"js","script":"function update(s){ return s; }","position":{"after":3},"mask":[64]},
              {"op":"move","shader":5,"position":{"after":"new"}},
              {"op":"muted","shader":2,"muted":true}]}' \
  http://localhost:8080/v1/scene/batch

# Mint an API token (mint permission required)
curl -X POST -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"name":"ops","expires_in_s":86400,"permissions":["mint"]}' \
  http://localhost:8080/v1/tokens

# Live JSON state stream
wscat -c "ws://localhost:8080/v1/scene/ws?full=json&access_token=$TOKEN"

# ... with what each shader touched, beside each frame
wscat -c "ws://localhost:8080/v1/scene/ws?full=json&include=frames,touched&access_token=$TOKEN"

# Follow the scene's changes
curl -N -H "Authorization: Bearer $TOKEN" http://localhost:8080/v1/scene/events

# Follow shader 2's console
curl -N -H "Authorization: Bearer $TOKEN" "http://localhost:8080/v1/shader/2/logs?follow=1"
```