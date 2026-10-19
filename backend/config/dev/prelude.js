// arclamp prelude — injected (prepended) into every sandbox script (§5.6).
// It wires the console helpers, a Response-shaped fetch() with AbortController
// support, and setTimeout/setInterval around the low-level Go bridges, and
// stays the seam where a future library loader (arclamp.require) plugs in.
//
// The surface deliberately mirrors the browser subset the sandbox supports:
//   - fetch(url, opts)           → Promise<Response>, resolved once the
//                                  response headers arrive (GET/POST/... ,
//                                  headers, body, signal); no CORS/same-origin
//   - AbortController            → { signal, abort() }; an aborted signal
//                                  rejects in-flight and future fetches, and
//                                  errors a body still streaming
//   - Response                   → .ok/.status/.headers.get(name), .body (a
//                                  ReadableStream of Uint8Array chunks), and
//                                  Promise-returning .text()/.json()/
//                                  .arrayBuffer() (up to 8 MiB)
//   - ReadableStream             → getReader() → read()/cancel()/releaseLock();
//                                  for await (const chunk of res.body)
//   - TextDecoder                → UTF-8 decode(bytes, { stream })
//   - setTimeout/setInterval     → numeric id; clears via clearTimeout/
//                                  clearInterval; native (pure V8) Promise
//                                  semantics preserved
//   - console.log/error/warn     → tagged LOG frames to the orchestrator
//
// The raw Go bridges (__arclamp_fetch, __arclamp_body_read/_cancel,
// __arclamp_utf8_decode, __arclamp_abort_controller, __arclamp_log) exist for
// the prelude; shaders should use the wrappers. A body fetched through the raw
// bridge holds its connection until it is read to the end or cancelled.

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

// fetch: wraps the Go bridge into a Response. The bridge resolves as soon as
// the response headers arrive, with { ok, status, headers, body } where body
// is the id of a body Go is still streaming; the Response reads it through a
// ReadableStream (res.body), and text()/json()/arrayBuffer() read it to the
// end. The wrapper normalizes headers (case-insensitive lookup) and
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
	return __arclamp_fetch(url, bridgeOpts).then(makeResponse);
}

// The size past which text()/json()/arrayBuffer() give up on a body (read a
// bigger one from res.body).
var __arclamp_max_buffered = 8 * 1024 * 1024;

// makeResponse turns the bridge's { ok, status, headers, body } into a
// Response. text()/json()/arrayBuffer() read the body to its end once,
// however many of them are called.
function makeResponse(r) {
	var stream = new ReadableStream(makeBodySource(r.body));
	var all = null;
	function readAll() {
		if (all) return all;
		if (stream.locked) return Promise.reject(new TypeError("Body has already been consumed"));
		var reader = stream.getReader(), parts = [], total = 0;
		all = new Promise(function (resolve, reject) {
			function next() {
				reader.read().then(function (x) {
					if (x.done) { resolve(__arclamp_join(parts, total)); return; }
					total += x.value.length;
					if (total > __arclamp_max_buffered) {
						reader.cancel();
						reject(new Error("response body over " + (__arclamp_max_buffered >> 20) +
							" MiB; read it from res.body instead"));
						return;
					}
					parts.push(x.value);
					next();
				}, reject);
			}
			next();
		});
		return all;
	}
	var res = {
		ok: r.ok,
		status: r.status,
		headers: makeHeaders(r.headers),
		body: stream,
		get bodyUsed() { return all !== null || stream.locked; },
		arrayBuffer: function () { return readAll().then(function (u) { return u.buffer; }); },
		text: function () {
			return readAll().then(function (u) {
				var s = __arclamp_utf8(u, u.length);
				return s.charCodeAt(0) === 0xFEFF ? s.slice(1) : s; // a BOM isn't text
			});
		},
		json: function () { return res.text().then(function (s) { return JSON.parse(s); }); }
	};
	return res;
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

// Response bodies. Go buffers up to 64 KiB of each body and stops reading the
// network while that is full. __arclamp_body_read copies what it holds into a
// SharedArrayBuffer (the one kind of buffer Go can write into), and Go calls
// __arclamp_body_wake(id) when a body has new bytes, has ended, or failed.
var __arclamp_bodies = {};
var __arclamp_scratch = new SharedArrayBuffer(64 * 1024);

function __arclamp_body_wake(id) {
	var b = __arclamp_bodies[id];
	if (b) b.pump();
}

// makeBodySource is the reading side of body `id`: read(resolve, reject)
// queues a read, cancel() closes the body. It pulls from Go while a read is
// waiting or less than 64 KiB is queued here, so a small body finishes moving
// into JS (and Go lets go of it) whether or not anything reads it. Reads
// reject with the fetch's error message ("Aborted", say), like fetch() does.
function makeBodySource(id) {
	var HWM = 64 * 1024;
	var queue = [], queued = 0, waiters = [], ended = false, failure = null;
	function pump() {
		while (!ended && failure === null && (waiters.length > queue.length || queued < HWM)) {
			var n;
			try {
				n = __arclamp_body_read(id, __arclamp_scratch);
			} catch (e) {
				failure = (e && e.message !== undefined) ? e.message : String(e);
				break;
			}
			if (n === 0) break; // nothing yet: Go wakes us
			if (n < 0) { ended = true; break; }
			// One native copy out of the scratch buffer into a chunk of its own.
			queue.push(new Uint8Array(new Uint8Array(__arclamp_scratch, 0, n)));
			queued += n;
		}
		if (ended || failure !== null) delete __arclamp_bodies[id];
		if (failure !== null) { queue = []; queued = 0; } // an error drops what's unread
		while (waiters.length && queue.length) {
			var c = queue.shift();
			queued -= c.length;
			waiters.shift().resolve({ value: c, done: false });
		}
		while (waiters.length && (ended || failure !== null)) {
			var w = waiters.shift();
			if (failure !== null) w.reject(failure); else w.resolve({ value: undefined, done: true });
		}
	}
	__arclamp_bodies[id] = { pump: pump };
	pump();
	return {
		read: function (resolve, reject) {
			waiters.push({ resolve: resolve, reject: reject });
			pump();
		},
		cancel: function () {
			if (!ended && failure === null) {
				__arclamp_body_cancel(id);
				delete __arclamp_bodies[id];
			}
			ended = true;
			queue = [];
			queued = 0;
			pump();
		}
	};
}

// ReadableStream: the subset a fetch body needs. getReader() returns a reader
// with read() → Promise<{ value: Uint8Array, done }>, cancel(), releaseLock()
// and closed; the stream itself has locked and cancel(), and is async
// iterable (for await (const chunk of res.body); breaking out cancels it).
// Only fetch() makes them: no streams of your own, tee() or pipes.
function ReadableStream(source) {
	if (!source || typeof source.read !== "function") {
		throw new TypeError("ReadableStream: only fetch() response bodies are supported");
	}
	this._source = source;
	this.locked = false;
}
ReadableStream.prototype.getReader = function () {
	return new ReadableStreamDefaultReader(this);
};
ReadableStream.prototype.cancel = function () {
	if (this.locked) return Promise.reject(new TypeError("ReadableStream is locked to a reader"));
	this._source.cancel();
	return Promise.resolve();
};
ReadableStream.prototype[Symbol.asyncIterator] = function () {
	var reader = this.getReader();
	return {
		next: function () {
			return reader.read().then(function (r) {
				if (r.done) reader.releaseLock();
				return r;
			}, function (e) {
				reader.releaseLock();
				throw e;
			});
		},
		return: function (value) {
			return reader.cancel().then(function () {
				reader.releaseLock();
				return { value: value, done: true };
			});
		}
	};
};
ReadableStream.prototype.values = ReadableStream.prototype[Symbol.asyncIterator];

function ReadableStreamDefaultReader(stream) {
	if (!(stream instanceof ReadableStream)) {
		throw new TypeError("ReadableStreamDefaultReader: not a ReadableStream");
	}
	if (stream.locked) throw new TypeError("ReadableStream is locked to a reader");
	stream.locked = true;
	this._stream = stream;
	var self = this;
	this.closed = new Promise(function (resolve, reject) {
		self._closed = resolve;
		self._failed = reject;
	});
}
ReadableStreamDefaultReader.prototype.read = function () {
	if (!this._stream) return Promise.reject(new TypeError("reader has been released"));
	var self = this, source = this._stream._source;
	return new Promise(function (resolve, reject) {
		source.read(function (r) {
			if (r.done) self._closed();
			resolve(r);
		}, function (e) {
			self._failed(e);
			reject(e);
		});
	});
};
ReadableStreamDefaultReader.prototype.cancel = function () {
	if (!this._stream) return Promise.reject(new TypeError("reader has been released"));
	this._stream._source.cancel();
	this._closed();
	return Promise.resolve();
};
ReadableStreamDefaultReader.prototype.releaseLock = function () {
	if (!this._stream) return;
	this._stream.locked = false;
	this._stream = null;
};

// TextDecoder: UTF-8, the web's default and the only encoding offered.
// decode(bytes, { stream: true }) holds back a character split across chunks
// until the next call; malformed bytes become U+FFFD (fatal isn't supported).
function TextDecoder(label, options) {
	var enc = label === undefined ? "utf-8" : String(label).trim().toLowerCase();
	if (enc !== "utf-8" && enc !== "utf8" && enc !== "unicode-1-1-utf-8") {
		throw new RangeError("TextDecoder: only utf-8 is supported, not " + label);
	}
	if (options && options.fatal) throw new TypeError("TextDecoder: fatal is not supported");
	this.encoding = "utf-8";
	this.fatal = false;
	this.ignoreBOM = !!(options && options.ignoreBOM);
	this._tail = null;  // the start of a character split across decode() calls
	this._start = true; // a BOM is only dropped at the start of the text
}
TextDecoder.prototype.decode = function (input, options) {
	var stream = !!(options && options.stream);
	var bytes = __arclamp_bytes(input);
	if (this._tail) {
		var joined = new Uint8Array(this._tail.length + bytes.length);
		joined.set(this._tail);
		joined.set(bytes, this._tail.length);
		bytes = joined;
		this._tail = null;
	}
	var n = stream ? __arclamp_utf8_complete(bytes) : bytes.length;
	if (n < bytes.length) this._tail = bytes.slice(n);
	var s = __arclamp_utf8(bytes, n);
	if (this._start && s.length) {
		if (!this.ignoreBOM && s.charCodeAt(0) === 0xFEFF) s = s.slice(1);
		this._start = false;
	}
	if (!stream) this._start = true;
	return s;
};

// __arclamp_bytes views a BufferSource (or nothing) as a Uint8Array.
function __arclamp_bytes(input) {
	if (input === undefined || input === null) return new Uint8Array(0);
	if (input instanceof Uint8Array) return input;
	if (input instanceof ArrayBuffer || input instanceof SharedArrayBuffer) return new Uint8Array(input);
	if (ArrayBuffer.isView(input)) return new Uint8Array(input.buffer, input.byteOffset, input.byteLength);
	throw new TypeError("TextDecoder: decode() takes an ArrayBuffer or a view of one");
}

// __arclamp_utf8_complete is how much of bytes ends on a whole character:
// all of it, unless it ends partway through a multi-byte sequence.
function __arclamp_utf8_complete(b) {
	var len = b.length, i = len - 1, k = 0;
	while (i >= 0 && k < 3 && (b[i] & 0xC0) === 0x80) { i--; k++; } // continuation bytes
	if (i < 0) return len;
	var lead = b[i];
	var need = lead >= 0xF0 ? 4 : lead >= 0xE0 ? 3 : lead >= 0xC0 ? 2 : 1;
	return (len - i) < need ? i : len;
}

// __arclamp_utf8 decodes bytes[0, n) as UTF-8 in Go, by way of a
// SharedArrayBuffer.
function __arclamp_utf8(bytes, n) {
	if (n === 0) return "";
	var sab = n <= __arclamp_scratch.byteLength ? __arclamp_scratch : new SharedArrayBuffer(n);
	new Uint8Array(sab, 0, n).set(bytes.subarray(0, n));
	return __arclamp_utf8_decode(sab, n);
}

function __arclamp_join(parts, total) {
	var out = new Uint8Array(total), off = 0;
	for (var i = 0; i < parts.length; i++) {
		out.set(parts[i], off);
		off += parts[i].length;
	}
	return out;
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