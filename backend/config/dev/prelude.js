// arclamp prelude — injected (prepended) into every sandbox script (§5.6).
// It wires the console helpers, a Response-shaped fetch() with AbortController
// support, and setTimeout/setInterval around the low-level Go bridges, and
// stays the seam where a future library loader (arclamp.require) plugs in.
//
// The surface deliberately mirrors the browser subset the sandbox supports:
//   - fetch(url, opts)           → Promise<Response> (GET/POST/... , headers,
//                                   body, signal); no CORS/same-origin
//   - AbortController            → { signal, abort() }; an aborted signal
//                                  rejects in-flight and future fetches
//   - Response                   → .ok/.status/.headers.get(name) and
//                                  Promise-returning .text()/.json()
//   - setTimeout/setInterval     → numeric id; clears via clearTimeout/
//                                  clearInterval; native (pure V8) Promise
//                                  semantics preserved
//   - console.log/error/warn     → tagged LOG frames to the orchestrator
//
// The raw Go bridges (__arclamp_fetch, __arclamp_abort_controller,
// __arclamp_log) exist for the prelude; shaders should use the wrappers.

var console = {
	log: function () {
		var a = [];
		for (var i = 0; i < arguments.length; i++) a.push(String(arguments[i]));
		return __arclamp_log(a.join(" "));
	},
	error: function () {
		var a = [];
		for (var i = 0; i < arguments.length; i++) a.push(String(arguments[i]));
		return __arclamp_log("[error] " + a.join(" "));
	},
	warn: function () {
		var a = [];
		for (var i = 0; i < arguments.length; i++) a.push(String(arguments[i]));
		return __arclamp_log("[warn] " + a.join(" "));
	}
};

// AbortController mirrors the browser primitive. The Go bridge allocates the
// authoritative state (numeric key) and a shared `abort` function; the signal
// object carries that key so every fetch can register against it. A signal
// whose controller has aborted carries the mark and rejects new fetches
// immediately, matching the browser's aborted-signal semantics.
function AbortController() {
	var go = __arclamp_abort_controller();
	var self = this;
	this.aborted = false;
	this.signal = {
		__arclamp_key: go.key,
		get aborted() { return self.aborted; }
	};
	this.abort = function () {
		if (self.aborted) return;
		self.aborted = true;
		go.abort();
	};
}

// AbortSignal.timeout(ms): a signal that aborts (as if controller.abort())
// after ms. The prelude carries the deadline on the signal; the Go bridge
// turns it into a per-fetch cancel, so a timed-out fetch rejects its promise
// with "Aborted" like an explicit abort.
function AbortSignal() {}
AbortSignal.timeout = function (ms) {
	return {
		__arclamp_timeout: ms,
		aborted: false
	};
};
AbortSignal.prototype.aborted = false;

// fetch: wraps the Go bridge into a Response object. The bridge resolves with
// { ok, status, body, headers }; the wrapper normalizes headers (case-
// insensitive lookup), makes body access promise-based like a browser, and
// pre-processes the request body the way a browser does:
//   - a non-string body is JSON.stringify'd and tagged application/json
//   - a non-empty string body defaults to text/plain;charset=UTF-8
// An explicit Content-Type header always wins.
function fetch(url, opts) {
	opts = opts || {};
	var hdrs = {};
	if (opts.headers) {
		if (typeof opts.headers === "string") {
			try { hdrs = JSON.parse(opts.headers); } catch (e) { hdrs = {}; }
		} else {
			hdrs = opts.headers;
		}
	}
	var signal = opts.signal || null;
	var body = opts.body;
	var hasCT = false, k;
	for (k in hdrs) {
		if (Object.prototype.hasOwnProperty.call(hdrs, k) && k.toLowerCase() === "content-type") {
			hasCT = true;
			break;
		}
	}
	if (body !== undefined && body !== null) {
		if (typeof body !== "string") {
			body = JSON.stringify(body);
			if (!hasCT) { hdrs["Content-Type"] = "application/json"; }
		} else if (body !== "" && !hasCT) {
			hdrs["Content-Type"] = "text/plain;charset=UTF-8";
		}
	} else {
		body = "";
	}
	var bridgeOpts = { method: opts.method || "GET", headers: JSON.stringify(hdrs), body: body };
	if (signal && (signal.__arclamp_key || signal.__arclamp_timeout)) {
		// A signal already aborted rejects before the request starts (the
		// controller.abort() case); AbortSignal.timeout() signals carry a
		// deadline instead and never have __arclamp_key, so they are passed
		// through for the bridge to arm a per-fetch cancel.
		if (signal.aborted) {
			return Promise.reject(new Error("The user aborted a request."));
		}
		bridgeOpts.signal = signal;
	}
	return __arclamp_fetch(url, bridgeOpts).then(function (r) {
		return {
			ok: r.ok,
			status: r.status,
			headers: makeHeaders(r.headers),
			text: function () { return Promise.resolve(r.body); },
			json: function () {
				return Promise.resolve(JSON.parse(r.body));
			}
		};
	});
}

// makeHeaders builds a case-insensitive headers map (lowercased keys).
function makeHeaders(raw) {
	var map = {};
	if (raw) {
		for (var k in raw) {
			if (Object.prototype.hasOwnProperty.call(raw, k)) {
				map[k.toLowerCase()] = raw[k];
			}
		}
	}
	return {
		get: function (name) {
			return map[String(name).toLowerCase()] || null;
		}
	};
}

// crypto: minimal Web Crypto surface for shaders (idempotency keys, request
// IDs). Plain V8 has no crypto; the UUID is generated by a Go bridge
// (RFC 4122 v4, crypto/rand).
var crypto = {
	randomUUID: function () { return __arclamp_random_uuid(); }
};

// atob/btoa: browser base64. The Go bridges do the encoding; the wrappers
// validate input and throw (as a browser does) rather than silently accept
// malformed base64.
function atob(s) {
	var out = __arclamp_atob(String(s));
	if (out === null || out === undefined) { throw new Error("InvalidCharacterError"); }
	return out;
}
function btoa(s) {
	return __arclamp_btoa(String(s));
}

// udp: raw datagram sockets. The Go bridge owns the socket and its reader
// goroutine; shaders pull datagrams when they want them (inside update() or a
// timer), so packets never interrupt the tick loop. `data` is a latin-1
// binary string: data.charCodeAt(i) === byte i (0-255), byte-exact for the
// full range — use charCodeAt-based encoding or atob/btoa for binary payloads.
//
//   var sock = udp.bind({ port: 6454, multicast: ["239.255.0.1"], queue: 512 });
//   var p = sock.recv();          // { data, host, port } | null (oldest first)
//   sock.send("192.168.1.10", 9000, "\u0000\u00ff");  // throws on bad addr/size
//   sock.stats();                 // { recv, dropped, queued } — QoS counters
//   sock.close();                 // idempotent; also closes on script reload
var udp = {
	bind: function (opts) {
		opts = opts || {};
		var go = __arclamp_udp_bind(JSON.stringify({
			port: opts.port | 0,
			host: opts.host || "0.0.0.0",
			multicast: Array.isArray(opts.multicast) ? opts.multicast
				: (opts.multicast ? [opts.multicast] : []),
			queue: opts.queue || 1024
		}));
		var key = go.key;
		return {
			key: key,
			local: go.local,
			recv: function () {
				var r = __arclamp_udp_recv(key);
				return r === null ? null : r;
			},
			drain: function (max) {
				if (!max) max = 1024;
				var out = [];
				for (var i = 0; i < max; i++) {
					var p = this.recv();
					if (p === null) break;
					out.push(p);
				}
				return out;
			},
			send: function (host, port, data) {
				__arclamp_udp_send(key, host, port, String(data));
			},
			stats: function () {
				return __arclamp_udp_stats(key);
			},
			close: function () {
				__arclamp_udp_close(key);
			}
		};
	}
};