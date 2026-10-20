// fetch() and the Response body (WHATWG Fetch) for the sandbox's web platform
// layer, over the Go fetch bridge (runtime.go, body.go). fetch() resolves once
// the response headers arrive; the body is a byte ReadableStream that pulls
// from Go's per-body buffer, so BYOB readers, tee, pipes and the body methods
// all work as the standards say. Runs last, after dom.js, streams.js and
// encoding.js.
//
// What fetch() does with its request (method, headers, body) is unchanged from
// the prelude version: it is not yet the standard Request handling.
(function () {
	"use strict";

	var G = globalThis;
	var web = G.__arclamp_web;
	var fetchBridge = G.__arclamp_fetch;
	var fetchAbort = G.__arclamp_fetch_abort;
	var bodyRead = G.__arclamp_body_read;
	var bodyCancel = G.__arclamp_body_cancel;
	var ReadableStream = G.ReadableStream;

	var CHUNK = 64 * 1024; // the largest read from Go, and the stream's high-water mark
	var scratch = new SharedArrayBuffer(CHUNK);

	// Bodies Go is still streaming, by fetch id. Go calls __arclamp_body_wake
	// when one has new bytes, has ended, or failed.
	var bodies = Object.create(null);
	Object.defineProperty(G, "__arclamp_body_wake", {
		value: function (id) {
			var b = bodies[id];
			if (b) b.wake();
		}
	});

	// makeBody is the byte stream for fetch `id`'s body. pull() reads what Go
	// holds (into a BYOB request's view when there is one) or waits for a
	// wake; at a 64 KiB high-water mark a small body moves into JS, and Go lets
	// go of it, whether or not anything reads it.
	function makeBody(id) {
		var controller = null, waiting = null, finished = false;

		function finish() {
			if (finished) return;
			finished = true;
			delete bodies[id];
			if (waiting) waiting();
		}

		// fill makes one read from Go; false means it had nothing yet.
		function fill() {
			if (finished) return true;
			var req = controller.byobRequest;
			var view = req ? req.view : null;
			var n;
			try {
				n = bodyRead(id, scratch, view ? Math.min(view.byteLength, CHUNK) : CHUNK);
			} catch (e) {
				finish();
				controller.error(new TypeError("fetch failed: " + e.message));
				return true;
			}
			if (n === 0) return false;
			if (n < 0) {
				finish();
				controller.close();
				if (req) req.respond(0);
				return true;
			}
			var bytes = new Uint8Array(scratch, 0, n);
			if (view) {
				view.set(bytes);
				req.respond(n);
			} else {
				controller.enqueue(new Uint8Array(bytes));
			}
			return true;
		}

		var stream = new ReadableStream({
			type: "bytes",
			start: function (c) { controller = c; },
			pull: function () {
				if (fill()) return;
				return new Promise(function (resolve) {
					waiting = function () {
						if (fill()) {
							waiting = null;
							resolve();
						}
					};
				});
			},
			cancel: function () {
				if (finished) return;
				finish();
				bodyCancel(id);
			}
		}, { highWaterMark: CHUNK });
		bodies[id] = { wake: function () { if (waiting) waiting(); } };
		return {
			stream: stream,
			// abort is "abort fetch" for the body: it errors the stream if it is
			// still readable (no-op otherwise) and lets go of Go's side.
			abort: function (reason) {
				controller.error(reason);
				finish();
			}
		};
	}

	// --- Response ---

	var responses = new WeakMap();
	var nullBodyStatus = [101, 103, 204, 205, 304];

	// Not exposed as a global: there is no Response constructor (yet), only
	// what fetch() returns.
	function Response() {
		throw new TypeError("Illegal constructor");
	}
	web.iface(Response, "Response", 0);

	function makeHeaders(raw) {
		var map = Object.create(null);
		if (raw) {
			Object.keys(raw).forEach(function (k) { map[k.toLowerCase()] = raw[k]; });
		}
		return {
			get: function (name) {
				var k = String(name).toLowerCase();
				return k in map ? map[k] : null;
			}
		};
	}

	function join(parts, total) {
		var out = new Uint8Array(total), off = 0;
		for (var i = 0; i < parts.length; i++) {
			out.set(parts[i], off);
			off += parts[i].length;
		}
		return out;
	}

	// consume is the body mixin's "consume body": unusable once disturbed or
	// locked, read to the end, then converted.
	function consume(res, convert) {
		try {
			var s = web.brand(responses, res, "Response");
			var stream = s.body;
			if (stream === null) return Promise.resolve(convert(new Uint8Array(0)));
			if (stream._disturbed || stream.locked) {
				return Promise.reject(new TypeError("Body is unusable: body has already been read"));
			}
			var reader = stream.getReader();
			var parts = [], total = 0;
			return new Promise(function (resolve, reject) {
				function next() {
					reader.read().then(function (r) {
						if (r.done) {
							try {
								resolve(convert(join(parts, total)));
							} catch (e) {
								reject(e);
							}
							return;
						}
						parts.push(r.value);
						total += r.value.length;
						next();
					}, reject);
				}
				next();
			});
		} catch (e) {
			return Promise.reject(e);
		}
	}

	web.members(Response.prototype, {
		get status() { return web.brand(responses, this, "Response").status; },
		get ok() {
			var s = web.brand(responses, this, "Response");
			return s.status >= 200 && s.status <= 299;
		},
		get headers() { return web.brand(responses, this, "Response").headers; },
		get body() { return web.brand(responses, this, "Response").body; },
		get bodyUsed() {
			var body = web.brand(responses, this, "Response").body;
			return body !== null && !!body._disturbed;
		},
		arrayBuffer() { return consume(this, function (u) { return u.buffer; }); },
		bytes() { return consume(this, function (u) { return u; }); },
		text() { return consume(this, web.utf8Decode); },
		json() { return consume(this, function (u) { return JSON.parse(web.utf8Decode(u)); }); }
	});

	// --- fetch ---

	// Open fetches by signal, so a signal reused for fetch after fetch doesn't
	// collect an abort algorithm (and with it a response) per fetch: entries
	// whose body is no longer readable are dropped when the next one is added.
	var bySignal = new WeakMap();

	function track(signal, entry) {
		var list = (bySignal.get(signal) || []).filter(function (e) {
			if (e.body && e.body.stream._state !== "readable") {
				e.remove();
				return false;
			}
			return true;
		});
		list.push(entry);
		bySignal.set(signal, list);
	}

	web.members(G, {
		fetch(input, init = undefined) {
			var argc = arguments.length;
			return new Promise(function (resolve, reject) {
				web.requireArgs(1, argc, "Failed to execute 'fetch'");
				var url = web.toUSVString(input);
				var opts = web.toDictionary(init, "RequestInit");
				var signal = opts.signal;
				if (signal === null) signal = undefined;
				if (signal !== undefined && !web.isAbortSignal(signal)) {
					throw new TypeError("Failed to execute 'fetch': member signal is not of type 'AbortSignal'");
				}
				if (signal !== undefined && web.signalState(signal).aborted) {
					reject(web.signalState(signal).reason);
					return;
				}

				var hdrs = {};
				if (opts.headers) {
					if (typeof opts.headers === "string") {
						try { hdrs = JSON.parse(opts.headers); } catch (e) { hdrs = {}; }
					} else {
						hdrs = opts.headers;
					}
				}
				var body = opts.body, hasCT = false;
				Object.keys(hdrs).forEach(function (k) {
					if (k.toLowerCase() === "content-type") hasCT = true;
				});
				if (body !== undefined && body !== null) {
					if (typeof body !== "string") {
						body = JSON.stringify(body);
						if (!hasCT) hdrs["Content-Type"] = "application/json";
					} else if (body !== "" && !hasCT) {
						hdrs["Content-Type"] = "text/plain;charset=UTF-8";
					}
				} else {
					body = "";
				}
				var method = opts.method === undefined ? "GET" : web.toDOMString(opts.method);

				var h = fetchBridge(url, { method: method, headers: JSON.stringify(hdrs), body: body });
				var id = h.id, settled = false, response = null;
				var entry = { body: null, remove: function () {} };
				if (signal !== undefined) {
					entry.remove = web.addAbortAlgorithm(signal, function () {
						var reason = web.signalState(signal).reason;
						if (!settled) {
							settled = true;
							reject(reason);
						}
						if (entry.body) entry.body.abort(reason);
						fetchAbort(id);
					});
					track(signal, entry);
				}
				h.response.then(function (meta) {
					if (settled) return;
					settled = true;
					response = Object.create(Response.prototype);
					var nullBody = method.toUpperCase() === "HEAD" || nullBodyStatus.indexOf(meta.status) >= 0;
					var stream = null;
					if (nullBody) {
						bodyCancel(id);
						entry.remove();
					} else {
						entry.body = makeBody(id);
						stream = entry.body.stream;
					}
					responses.set(response, { status: meta.status, headers: makeHeaders(meta.headers), body: stream });
					resolve(response);
				}, function (msg) {
					if (settled) return;
					settled = true;
					entry.remove();
					reject(new TypeError("fetch failed: " + msg));
				});
			});
		}
	});
})();
