// Headers, Request, Response and fetch() (WHATWG Fetch) for the sandbox's web
// platform layer, over the Go fetch bridge (runtime.go, body.go). The sandbox
// is a WinterTC runtime that supports neither CORS nor cookies: it has no
// origin, so there is no CORS protocol and every response is "basic", and the
// forbidden header lists are WinterTC's shorter ones (Cookie, Set-Cookie and
// Origin are allowed). With no API base URL, relative URLs are a TypeError.
//
// Go makes one HTTP request per call: redirects, cache-mode headers,
// integrity and the rest of the fetch algorithm run here. A response body is
// a byte ReadableStream that pulls from Go's per-body buffer; a ReadableStream
// request body streams to Go through a bounded buffer the same way. Runs
// last, after dom.js, streams.js, encoding.js, url.js, file.js and
// formdata.js.
(function () {
	"use strict";

	var G = globalThis;
	var web = G.__arclamp_web;
	var fetchBridge = G.__arclamp_fetch;
	var fetchAbort = G.__arclamp_fetch_abort;
	var bodyRead = G.__arclamp_body_read;
	var bodyCancel = G.__arclamp_body_cancel;
	var uploadWrite = G.__arclamp_upload_write;
	var uploadEnd = G.__arclamp_upload_end;
	var digest = G.__arclamp_digest;
	var ReadableStream = G.ReadableStream;
	var TransformStream = G.TransformStream;
	var TextDecoderStream = G.TextDecoderStream;
	var URL = G.URL;
	var URLSearchParams = G.URLSearchParams;
	var AbortSignal = G.AbortSignal;
	var abortSignalAny = AbortSignal.any;
	var searchParamsToString = URLSearchParams.prototype.toString;

	var CHUNK = 64 * 1024; // the largest read from Go, and the stream's high-water mark
	var scratch = new SharedArrayBuffer(CHUNK);

	// --- byte strings, methods and header names ---

	function asciiLower(s) {
		return s.replace(/[A-Z]+/g, function (c) { return c.toLowerCase(); });
	}

	var tokenRe = /^[!#$%&'*+\-.^_`|~0-9A-Za-z]+$/;

	function isToken(s) { return tokenRe.test(s); }

	// A header value has no leading or trailing tab or space, and no NUL, CR
	// or LF.
	function isHeaderValue(v) { return !/^[\t ]|[\t ]$|[\0\n\r]/.test(v); }

	// normalizeValue strips leading and trailing HTTP whitespace.
	function normalizeValue(v) { return v.replace(/^[\t\n\r ]+|[\t\n\r ]+$/g, ""); }

	function isForbiddenMethod(m) {
		var l = asciiLower(m);
		return l === "connect" || l === "trace" || l === "track";
	}

	var normalMethods = ["DELETE", "GET", "HEAD", "OPTIONS", "POST", "PUT"];

	// normalizeMethod uppercases the standard methods; m is a token.
	function normalizeMethod(m) {
		var u = m.toUpperCase();
		return normalMethods.indexOf(u) >= 0 ? u : m;
	}

	function isCorsSafelistedMethod(m) { return m === "GET" || m === "HEAD" || m === "POST"; }

	// collectQuotedString is "collect an HTTP quoted string" from s at pos.i;
	// with extract, the unquoted value, else the span as written.
	function collectQuotedString(s, pos, extract) {
		var start = pos.i, value = "";
		pos.i++; // the opening quote
		for (;;) {
			var j = pos.i;
			while (pos.i < s.length && s[pos.i] !== "\"" && s[pos.i] !== "\\") pos.i++;
			value += s.slice(j, pos.i);
			if (pos.i >= s.length) break;
			var c = s[pos.i++];
			if (c === "\\") {
				if (pos.i >= s.length) {
					value += "\\";
					break;
				}
				value += s[pos.i++];
			} else {
				break; // the closing quote
			}
		}
		return extract ? value : s.slice(start, pos.i);
	}

	// decodeSplit is "get, decode, and split" on a header value: the
	// comma-separated values, commas inside quoted strings kept.
	function decodeSplit(input) {
		var pos = { i: 0 }, values = [], temp = "";
		for (;;) {
			var j = pos.i;
			while (pos.i < input.length && input[pos.i] !== "\"" && input[pos.i] !== ",") pos.i++;
			temp += input.slice(j, pos.i);
			if (pos.i < input.length && input[pos.i] === "\"") {
				temp += collectQuotedString(input, pos, false);
				if (pos.i < input.length) continue;
			}
			values.push(temp.replace(/^[\t ]+|[\t ]+$/g, ""));
			temp = "";
			if (pos.i >= input.length) return values;
			pos.i++; // the comma
		}
	}

	// --- header lists ---

	// A header list is its [name, value] pairs, and their sort-and-combine,
	// cached until it next changes.
	function newHeaderList(items) { return { items: items || [], sorted: null }; }

	function copyHeaderList(hl) {
		return newHeaderList(hl.items.map(function (h) { return [h[0], h[1]]; }));
	}

	function listContains(hl, name) {
		var n = asciiLower(name);
		return hl.items.some(function (h) { return asciiLower(h[0]) === n; });
	}

	function listGet(hl, name) {
		var n = asciiLower(name), values = [];
		hl.items.forEach(function (h) {
			if (asciiLower(h[0]) === n) values.push(h[1]);
		});
		return values.length === 0 ? null : values.join(", ");
	}

	function listAppend(hl, name, value) {
		var n = asciiLower(name);
		for (var i = 0; i < hl.items.length; i++) {
			if (asciiLower(hl.items[i][0]) === n) {
				name = hl.items[i][0];
				break;
			}
		}
		hl.items.push([name, value]);
		hl.sorted = null;
	}

	function listDelete(hl, name) {
		var n = asciiLower(name);
		hl.items = hl.items.filter(function (h) { return asciiLower(h[0]) !== n; });
		hl.sorted = null;
	}

	function listSet(hl, name, value) {
		var n = asciiLower(name), first = -1;
		hl.items = hl.items.filter(function (h, i) {
			if (asciiLower(h[0]) !== n) return true;
			if (first >= 0) return false;
			first = i;
			return true;
		});
		if (first >= 0) {
			for (var i = 0; i < hl.items.length; i++) {
				if (asciiLower(hl.items[i][0]) === n) {
					hl.items[i][1] = value;
					break;
				}
			}
		} else {
			hl.items.push([name, value]);
		}
		hl.sorted = null;
	}

	function sortAndCombine(hl) {
		if (hl.sorted !== null) return hl.sorted;
		var names = [];
		hl.items.forEach(function (h) {
			var n = asciiLower(h[0]);
			if (names.indexOf(n) < 0) names.push(n);
		});
		names.sort();
		var out = [];
		names.forEach(function (n) {
			if (n === "set-cookie") {
				hl.items.forEach(function (h) {
					if (asciiLower(h[0]) === n) out.push([n, h[1]]);
				});
			} else {
				out.push([n, listGet(hl, n)]);
			}
		});
		hl.sorted = out;
		return out;
	}

	// --- forbidden and safelisted headers ---

	// WinterTC's forbidden request-header names, for a user agent that
	// supports neither CORS nor cookies.
	var forbiddenRequestHeaders = [
		"accept-charset", "accept-encoding", "connection", "content-length", "date", "dnt", "expect",
		"host", "keep-alive", "referer", "te", "trailer", "transfer-encoding", "upgrade", "via"
	];

	function isForbiddenRequestHeader(name, value) {
		var n = asciiLower(name);
		if (forbiddenRequestHeaders.indexOf(n) >= 0) return true;
		if (n.slice(0, 6) === "proxy-" || n.slice(0, 4) === "sec-") return true;
		if (n === "x-http-method" || n === "x-http-method-override" || n === "x-method-override") {
			return decodeSplit(value).some(isForbiddenMethod);
		}
		return false;
	}

	// Without cookies, no response header is forbidden.
	function isForbiddenResponseHeaderName() { return false; }

	function hasCorsUnsafeByte(v) {
		return /[\x00-\x08\x0A-\x1F"():<>?@[\\\]{}\x7F]/.test(v);
	}

	function isCorsSafelistedRequestHeader(name, value) {
		if (value.length > 128) return false;
		switch (asciiLower(name)) {
		case "accept":
			return !hasCorsUnsafeByte(value);
		case "accept-language":
		case "content-language":
			return /^[0-9A-Za-z *,\-.;=]*$/.test(value);
		case "content-type":
			if (hasCorsUnsafeByte(value)) return false;
			var m = parseMimeType(value);
			if (m === null) return false;
			var essence = m.type + "/" + m.subtype;
			return essence === "application/x-www-form-urlencoded" || essence === "multipart/form-data" || essence === "text/plain";
		case "range":
			var r = parseSingleRange(value, false);
			return r !== null && r[0] !== null;
		}
		return false;
	}

	var noCorsSafelistedNames = ["accept", "accept-language", "content-language", "content-type"];

	function isNoCorsSafelistedName(name) { return noCorsSafelistedNames.indexOf(asciiLower(name)) >= 0; }

	function isNoCorsSafelistedRequestHeader(name, value) {
		return isNoCorsSafelistedName(name) && isCorsSafelistedRequestHeader(name, value);
	}

	function isPrivilegedNoCorsName(name) { return asciiLower(name) === "range"; }

	function removePrivilegedNoCors(hl) { listDelete(hl, "range"); }

	// parseSingleRange is "parse a single range header value": [start, end],
	// either null, or null for failure.
	function parseSingleRange(value, allowWhitespace) {
		var ws = allowWhitespace ? "[\\t ]*" : "";
		var m = new RegExp("^bytes" + ws + "=" + ws + "([0-9]*)" + ws + "-" + ws + "([0-9]*)$").exec(value);
		if (!m) return null;
		var start = m[1] === "" ? null : Number(m[1]);
		var end = m[2] === "" ? null : Number(m[2]);
		if (start === null && end === null) return null;
		if (start !== null && end !== null && start > end) return null;
		return [start, end];
	}

	// --- MIME types (MIME Sniffing) ---

	var quotedTokenRe = /^[\t\x20-\x7E\x80-\xFF]*$/;

	// parseMimeType is "parse a MIME type": { type, subtype, params } (params
	// as [name, value] pairs), or null for failure.
	function parseMimeType(input) {
		input = input.replace(/^[\t\n\r ]+|[\t\n\r ]+$/g, "");
		var pos = { i: 0 };
		var slash = input.indexOf("/");
		if (slash < 0) return null;
		var type = input.slice(0, slash);
		if (!isToken(type)) return null;
		pos.i = slash + 1;
		var j = pos.i;
		while (pos.i < input.length && input[pos.i] !== ";") pos.i++;
		var subtype = input.slice(j, pos.i).replace(/[\t\n\r ]+$/, "");
		if (!isToken(subtype)) return null;
		var mime = { type: asciiLower(type), subtype: asciiLower(subtype), params: [] };
		while (pos.i < input.length) {
			pos.i++; // the semicolon
			while (pos.i < input.length && /[\t\n\r ]/.test(input[pos.i])) pos.i++;
			j = pos.i;
			while (pos.i < input.length && input[pos.i] !== ";" && input[pos.i] !== "=") pos.i++;
			var name = asciiLower(input.slice(j, pos.i));
			if (pos.i < input.length) {
				if (input[pos.i] === ";") continue;
				pos.i++; // the equals sign
			}
			if (pos.i >= input.length) break;
			var value;
			if (input[pos.i] === "\"") {
				value = collectQuotedString(input, pos, true);
				while (pos.i < input.length && input[pos.i] !== ";") pos.i++;
			} else {
				j = pos.i;
				while (pos.i < input.length && input[pos.i] !== ";") pos.i++;
				value = input.slice(j, pos.i).replace(/[\t\n\r ]+$/, "");
				if (value === "") continue;
			}
			if (name !== "" && isToken(name) && quotedTokenRe.test(value) && !mimeParam(mime, name)) {
				mime.params.push([name, value]);
			}
		}
		return mime;
	}

	function mimeParam(mime, name) {
		for (var i = 0; i < mime.params.length; i++) {
			if (mime.params[i][0] === name) return mime.params[i];
		}
		return null;
	}

	function serializeMimeType(mime) {
		var s = mime.type + "/" + mime.subtype;
		mime.params.forEach(function (p) {
			var v = p[1];
			if (v === "" || !isToken(v)) v = "\"" + v.replace(/["\\]/g, "\\$&") + "\"";
			s += ";" + p[0] + "=" + v;
		});
		return s;
	}

	// extractMimeType is "extract a MIME type" from a header list, or null.
	function extractMimeType(hl) {
		var value = listGet(hl, "Content-Type");
		if (value === null) return null;
		var charset = null, essence = null, mime = null;
		decodeSplit(value).forEach(function (v) {
			var t = parseMimeType(v);
			if (t === null || (t.type === "*" && t.subtype === "*")) return;
			mime = t;
			var e = t.type + "/" + t.subtype;
			if (e !== essence) {
				var cs = mimeParam(t, "charset");
				charset = cs ? cs[1] : null;
				essence = e;
			} else if (!mimeParam(t, "charset") && charset !== null) {
				t.params.push(["charset", charset]);
			}
		});
		return mime;
	}

	// --- Headers ---

	var headersSlots = new WeakMap(); // Headers → { hl, guard }

	function Headers(init = undefined) {
		web.requireNew(new.target, "Headers");
		var s = { hl: newHeaderList(), guard: "none" };
		headersSlots.set(this, s);
		if (init !== undefined) fillHeaders(s, convertHeadersInit(init, "Failed to construct 'Headers'"));
	}
	web.iface(Headers, "Headers", 0);

	function makeHeaders(hl, guard) {
		var h = Object.create(Headers.prototype);
		headersSlots.set(h, { hl: hl, guard: guard });
		return h;
	}

	// convertHeadersInit converts a HeadersInit, (sequence<sequence<ByteString>>
	// or record<ByteString, ByteString>), to { seq } or { rec }, both lists of
	// pairs; only an object converts.
	function convertHeadersInit(v, what) {
		if (v === null || (typeof v !== "object" && typeof v !== "function")) {
			throw new TypeError(what + ": The provided value is not of type '(record<ByteString, ByteString> or sequence<sequence<ByteString>>)'");
		}
		var method = v[Symbol.iterator];
		if (method !== undefined && method !== null) {
			if (typeof method !== "function") throw new TypeError(what + ": @@iterator is not a function");
			var seq = [];
			for (var it = method.call(v), step; !(step = it.next()).done;) {
				seq.push(web.toSequence(step.value, what + ": a header", web.toByteString));
			}
			return { seq: seq };
		}
		var rec = [], index = Object.create(null);
		Reflect.ownKeys(v).forEach(function (key) {
			var desc = Reflect.getOwnPropertyDescriptor(v, key);
			if (desc === undefined || !desc.enumerable) return;
			var k = web.toByteString(key);
			var val = web.toByteString(v[key]);
			if (k in index) rec[index[k]][1] = val;
			else index[k] = rec.push([k, val]) - 1;
		});
		return { rec: rec };
	}

	function fillHeaders(s, init) {
		if (init.seq) {
			init.seq.forEach(function (h) {
				if (h.length !== 2) throw new TypeError("Headers: a header must be a [name, value] pair, not " + h.length + " items");
				appendHeader(s, h[0], h[1]);
			});
		} else {
			init.rec.forEach(function (h) { appendHeader(s, h[0], h[1]); });
		}
	}

	// validateHeader is the Headers "validate" algorithm: a TypeError for a
	// bad name or value or an immutable guard, false for a header the guard
	// drops.
	function validateHeader(s, name, value) {
		if (!isToken(name)) throw new TypeError("Headers: invalid header name \"" + name + "\"");
		if (!isHeaderValue(value)) throw new TypeError("Headers: invalid value for header \"" + name + "\"");
		if (s.guard === "immutable") throw new TypeError("Headers: the headers are immutable");
		if (s.guard === "request" && isForbiddenRequestHeader(name, value)) return false;
		if (s.guard === "response" && isForbiddenResponseHeaderName(name)) return false;
		return true;
	}

	function appendHeader(s, name, value) {
		value = normalizeValue(value);
		if (!validateHeader(s, name, value)) return;
		if (s.guard === "request-no-cors") {
			var temp = listGet(s.hl, name);
			temp = temp === null ? value : temp + ", " + value;
			if (!isNoCorsSafelistedRequestHeader(name, temp)) return;
		}
		listAppend(s.hl, name, value);
		if (s.guard === "request-no-cors") removePrivilegedNoCors(s.hl);
	}

	web.members(Headers.prototype, {
		append(name, value) {
			var s = web.brand(headersSlots, this, "Headers");
			web.requireArgs(2, arguments.length, "Failed to execute 'append' on 'Headers'");
			appendHeader(s, web.toByteString(name), web.toByteString(value));
		},
		delete(name) {
			var s = web.brand(headersSlots, this, "Headers");
			web.requireArgs(1, arguments.length, "Failed to execute 'delete' on 'Headers'");
			name = web.toByteString(name);
			if (!validateHeader(s, name, "")) return;
			if (s.guard === "request-no-cors" && !isNoCorsSafelistedName(name) && !isPrivilegedNoCorsName(name)) return;
			if (!listContains(s.hl, name)) return;
			listDelete(s.hl, name);
			if (s.guard === "request-no-cors") removePrivilegedNoCors(s.hl);
		},
		get(name) {
			var s = web.brand(headersSlots, this, "Headers");
			web.requireArgs(1, arguments.length, "Failed to execute 'get' on 'Headers'");
			name = web.toByteString(name);
			if (!isToken(name)) throw new TypeError("Headers: invalid header name \"" + name + "\"");
			return listGet(s.hl, name);
		},
		getSetCookie() {
			var s = web.brand(headersSlots, this, "Headers");
			return s.hl.items.filter(function (h) { return asciiLower(h[0]) === "set-cookie"; }).map(function (h) { return h[1]; });
		},
		has(name) {
			var s = web.brand(headersSlots, this, "Headers");
			web.requireArgs(1, arguments.length, "Failed to execute 'has' on 'Headers'");
			name = web.toByteString(name);
			if (!isToken(name)) throw new TypeError("Headers: invalid header name \"" + name + "\"");
			return listContains(s.hl, name);
		},
		set(name, value) {
			var s = web.brand(headersSlots, this, "Headers");
			web.requireArgs(2, arguments.length, "Failed to execute 'set' on 'Headers'");
			name = web.toByteString(name);
			value = normalizeValue(web.toByteString(value));
			if (!validateHeader(s, name, value)) return;
			if (s.guard === "request-no-cors" && !isNoCorsSafelistedRequestHeader(name, value)) return;
			listSet(s.hl, name, value);
			if (s.guard === "request-no-cors") removePrivilegedNoCors(s.hl);
		}
	});
	web.pairIterable(Headers, "Headers", headersSlots, function (h) { return sortAndCombine(headersSlots.get(h).hl); });
	web.expose("Headers", Headers);

	// --- bodies ---

	// A body is { stream, source, length, bytes }: source is null (a stream
	// body), the bytes, a Blob or a FormData; bytes are what a non-null
	// source sends, kept so a redirect can send them again.

	function isReadableStream(v) {
		return v !== null && typeof v === "object" &&
			Object.prototype.hasOwnProperty.call(v, "_readableStreamController") && v instanceof ReadableStream;
	}

	function isURLSearchParams(v) {
		if (v === null || typeof v !== "object") return false;
		try {
			searchParamsToString.call(v);
			return true;
		} catch (e) {
			return false;
		}
	}

	function disturbed(stream) { return !!stream._disturbed; }

	function readable(stream) { return stream._state === "readable"; }

	// errorStream errors a stream the platform made, if it is still readable.
	function errorStream(stream, e) {
		if (readable(stream)) stream._readableStreamController.error(e);
	}

	function unusable(body) { return body !== null && (disturbed(body.stream) || body.stream.locked); }

	// convertBodyInit converts a BodyInit, (ReadableStream or Blob or
	// BufferSource or FormData or URLSearchParams or USVString).
	function convertBodyInit(v) {
		if (isReadableStream(v) || web.isBlob(v) || web.isFormData(v) || isURLSearchParams(v)) return v;
		if (web.isBufferSource(v)) return v;
		return web.toUSVString(v);
	}

	function bytesStream(bytes) {
		return new ReadableStream(web.dict({
			type: "bytes",
			start: function (c) {
				if (bytes.length > 0) c.enqueue(new Uint8Array(bytes));
				c.close();
			}
		}), web.dict({}));
	}

	function bytesBody(bytes, source) {
		return { stream: bytesStream(bytes), source: source === undefined ? bytes : source, length: bytes.length, bytes: bytes };
	}

	// extractBody is "extract a body with type" from a converted BodyInit or
	// a byte sequence (a Uint8Array): { body, type }.
	function extractBody(object, keepalive) {
		if (isReadableStream(object)) {
			if (keepalive) throw new TypeError("A keepalive request can't have a ReadableStream body");
			if (disturbed(object) || object.locked) throw new TypeError("The ReadableStream body is disturbed or locked");
			return { body: { stream: object, source: null, length: null, bytes: null }, type: null };
		}
		if (web.isBlob(object)) {
			var bb = web.blobBytes(object);
			return {
				body: { stream: web.blobStream(object), source: object, length: bb.length, bytes: bb },
				type: web.blobType(object) === "" ? null : web.blobType(object)
			};
		}
		if (web.isBufferSource(object)) return { body: bytesBody(web.bufferSourceCopy(object)), type: null };
		if (web.isFormData(object)) {
			var enc = web.multipartEncode(web.formDataEntries(object));
			return { body: bytesBody(enc.bytes, object), type: "multipart/form-data; boundary=" + enc.boundary };
		}
		if (isURLSearchParams(object)) {
			return { body: bytesBody(web.utf8Encode(searchParamsToString.call(object))), type: "application/x-www-form-urlencoded;charset=UTF-8" };
		}
		return { body: bytesBody(web.utf8Encode(object)), type: "text/plain;charset=UTF-8" };
	}

	// cloneBody is a body's "clone": its stream teed, one branch each.
	function cloneBody(body) {
		var branches = tee(body.stream);
		body.stream = branches[0];
		return { stream: branches[1], source: body.source, length: body.length, bytes: body.bytes };
	}

	// tee is the Streams Standard's "tee" as Fetch uses it, cloning chunks for
	// the second branch. The polyfill tees a byte stream that way already; a
	// default stream tees here (ReadableStreamDefaultTee), its buffer chunks
	// cloned (there is no structuredClone for anything else).
	function tee(stream) {
		if (stream._readableStreamController instanceof G.ReadableByteStreamController) return stream.tee();
		var reader = stream.getReader();
		var reading = false, readAgain = false, canceled1 = false, canceled2 = false, reason1, reason2;
		var c1 = null, c2 = null, resolveCancel;
		var cancelPromise = new Promise(function (r) { resolveCancel = r; });
		function pull() {
			if (reading) {
				readAgain = true;
				return Promise.resolve();
			}
			reading = true;
			reader.read().then(function (r) {
				if (r.done) {
					reading = false;
					if (!canceled1) c1.close();
					if (!canceled2) c2.close();
					if (!canceled1 || !canceled2) resolveCancel(undefined);
					return;
				}
				readAgain = false;
				var chunk2 = r.value;
				if (!canceled2) {
					try {
						chunk2 = cloneChunk(chunk2);
					} catch (e) {
						c1.error(e);
						c2.error(e);
						resolveCancel(reader.cancel(e));
						return;
					}
				}
				if (!canceled1) c1.enqueue(r.value);
				if (!canceled2) c2.enqueue(chunk2);
				reading = false;
				if (readAgain) pull();
			}, function () {
				reading = false;
			});
			return Promise.resolve();
		}
		function branch(n) {
			return new ReadableStream(web.dict({
				start: function (c) {
					if (n === 1) c1 = c;
					else c2 = c;
				},
				pull: pull,
				cancel: function (reason) {
					if (n === 1) {
						canceled1 = true;
						reason1 = reason;
					} else {
						canceled2 = true;
						reason2 = reason;
					}
					if (canceled1 && canceled2) resolveCancel(reader.cancel([reason1, reason2]));
					return cancelPromise;
				}
			}), web.dict({}));
		}
		var branches = [branch(1), branch(2)];
		reader.closed.catch(function (e) {
			c1.error(e);
			c2.error(e);
			if (!canceled1 || !canceled2) resolveCancel(undefined);
		});
		return branches;
	}

	// cloneChunk is StructuredClone for a buffer or a view of one.
	function cloneChunk(v) {
		if (v instanceof ArrayBuffer) return v.slice(0);
		if (!ArrayBuffer.isView(v)) return v;
		var buffer = v.buffer.slice(0);
		if (v instanceof DataView) return new DataView(buffer, v.byteOffset, v.byteLength);
		return new G[typedArrayTag.call(v)](buffer, v.byteOffset, v.length);
	}

	var typedArrayTag = Object.getOwnPropertyDescriptor(Object.getPrototypeOf(Uint8Array.prototype), Symbol.toStringTag).get;

	function isUint8Array(v) { return typedArrayTag.call(v) === "Uint8Array"; }

	function concat(parts, total) {
		var out = new Uint8Array(total), off = 0;
		for (var i = 0; i < parts.length; i++) {
			out.set(parts[i], off);
			off += parts[i].length;
		}
		return out;
	}

	// fullyRead reads a stream to its end: a promise for { bytes }, rejected
	// with a TypeError for a chunk that isn't a Uint8Array. The bytes come in
	// a prototype-less box, which can't be a thenable: resolved with a
	// Uint8Array itself, the promise would hand it to any
	// Object.prototype.then a shader defines.
	function fullyRead(stream) {
		var reader = stream.getReader();
		var parts = [], total = 0;
		return new Promise(function (resolve, reject) {
			function next() {
				reader.read().then(function (r) {
					// r is a read result unless something (an
					// Object.prototype.then) got between the stream and here.
					if (r === null || typeof r !== "object") {
						reject(new TypeError("The body's stream gave a malformed read result"));
						return;
					}
					if (r.done) {
						resolve(web.dict({ bytes: concat(parts, total) }));
						return;
					}
					if (!isUint8Array(r.value)) {
						reject(new TypeError("The body's stream gave a chunk that isn't a Uint8Array"));
						return;
					}
					parts.push(new Uint8Array(r.value));
					total += r.value.length;
					next();
				}, reject);
			}
			next();
		});
	}

	// consumeBody is the body mixin's "consume body".
	function consumeBody(body, convert) {
		// An errored body rejects with its error, already rejected, and as
		// often as it is read: browsers do, and WPT has it so (the standard
		// would have it locked, a TypeError, from the second read on).
		if (body !== null && body.stream._state === "errored") return Promise.reject(body.stream._storedError);
		if (unusable(body)) return Promise.reject(new TypeError("Body is unusable: it has already been read"));
		if (body === null) {
			return new Promise(function (resolve) { resolve(convert(new Uint8Array(0))); });
		}
		return fullyRead(body.stream).then(function (read) { return convert(read.bytes); });
	}

	// bodyMixin installs the Body interface mixin on proto; get gives an
	// object's { body, headerList } (and brand-checks it).
	function bodyMixin(proto, get) {
		function consume(obj, convert) {
			try {
				var o = get(obj);
				return consumeBody(o.body, function (bytes) { return convert(bytes, o); });
			} catch (e) {
				return Promise.reject(e);
			}
		}
		web.members(proto, {
			get body() {
				var b = get(this).body;
				return b === null ? null : b.stream;
			},
			get bodyUsed() {
				var b = get(this).body;
				return b !== null && disturbed(b.stream);
			},
			arrayBuffer() { return consume(this, function (bytes) { return bytes.buffer; }); },
			blob() {
				return consume(this, function (bytes, o) {
					var mime = extractMimeType(o.headerList);
					return web.makeBlob(bytes, mime === null ? "" : serializeMimeType(mime));
				});
			},
			bytes() { return consume(this, function (bytes) { return bytes; }); },
			formData() {
				return consume(this, function (bytes, o) {
					var mime = extractMimeType(o.headerList);
					if (mime !== null) {
						var essence = mime.type + "/" + mime.subtype;
						if (essence === "multipart/form-data") {
							var boundary = mimeParam(mime, "boundary");
							return web.makeFormData(web.multipartParse(bytes, boundary ? boundary[1] : null));
						}
						if (essence === "application/x-www-form-urlencoded") {
							return web.makeFormData(web.urlencodedParse(bytes));
						}
					}
					throw new TypeError("Could not parse the body as FormData: unsupported Content-Type");
				});
			},
			json() { return consume(this, function (bytes) { return JSON.parse(web.utf8Decode(bytes)); }); },
			text() { return consume(this, web.utf8Decode); },
			textStream() {
				var b = get(this).body;
				if (unusable(b)) throw new TypeError("Body is unusable: it has already been read");
				if (b === null) return new ReadableStream(web.dict({ start: function (c) { c.close(); } }), web.dict({}));
				return b.stream.pipeThrough(new TextDecoderStream(), web.dict({}));
			}
		});
	}

	// --- URLs ---

	// parseURL parses a URL against base, or else the API base URL, or
	// returns null. The sandbox has no API base URL, so a relative URL fails;
	// the WPT harness sets web.apiBaseURL to its page's URL.
	function parseURL(s, base) {
		if (base === undefined) base = web.apiBaseURL;
		try {
			return base === undefined ? new URL(s) : new URL(s, base);
		} catch (e) {
			return null;
		}
	}

	function withoutFragment(href) {
		var i = href.indexOf("#");
		return i < 0 ? href : href.slice(0, i);
	}

	function fragmentOf(href) {
		var i = href.indexOf("#");
		return i < 0 ? null : href.slice(i + 1);
	}

	function originOf(u) {
		return u.protocol + "//" + u.host;
	}

	// --- Request ---

	var requestSlots = new WeakMap(); // Request → { request, headers, signal }

	function newRequest(url) {
		return {
			method: "GET", urlList: [url], headerList: newHeaderList(), body: null,
			mode: "no-cors", credentials: "same-origin", cache: "default", redirect: "follow",
			integrity: "", keepalive: false, referrer: "client", referrerPolicy: "", priority: "auto",
			reloadNavigation: false, historyNavigation: false, redirectCount: 0, preventNoCacheModification: false
		};
	}

	function copyRequest(r) {
		var c = {};
		Object.keys(r).forEach(function (k) { c[k] = r[k]; });
		c.urlList = r.urlList.slice();
		c.headerList = copyHeaderList(r.headerList);
		c.body = null;
		return c;
	}

	function cloneRequest(r) {
		var c = copyRequest(r);
		if (r.body !== null) c.body = cloneBody(r.body);
		return c;
	}

	function currentURL(r) { return r.urlList[r.urlList.length - 1]; }

	function enumConverter(name, values) {
		return function (v) {
			var s = web.toDOMString(v);
			if (values.indexOf(s) < 0) throw new TypeError("'" + s + "' is not a valid value for enumeration " + name);
			return s;
		};
	}

	var toRequestCache = enumConverter("RequestCache", ["default", "no-store", "reload", "no-cache", "force-cache", "only-if-cached"]);
	var toRequestCredentials = enumConverter("RequestCredentials", ["omit", "same-origin", "include"]);
	var toRequestDuplex = enumConverter("RequestDuplex", ["half"]);
	var toRequestMode = enumConverter("RequestMode", ["navigate", "same-origin", "no-cors", "cors"]);
	var toRequestPriority = enumConverter("RequestPriority", ["high", "low", "auto"]);
	var toRequestRedirect = enumConverter("RequestRedirect", ["follow", "error", "manual"]);
	var toReferrerPolicy = enumConverter("ReferrerPolicy", [
		"", "no-referrer", "no-referrer-when-downgrade", "same-origin", "origin", "strict-origin",
		"origin-when-cross-origin", "strict-origin-when-cross-origin", "unsafe-url"
	]);

	// convertRequestInit converts a RequestInit, its members in order; the
	// result has only the members that exist.
	function convertRequestInit(init) {
		var d = web.toDictionary(init, "RequestInit");
		var out = {}, v;
		if ((v = d.body) !== undefined) out.body = v === null ? null : convertBodyInit(v);
		if ((v = d.cache) !== undefined) out.cache = toRequestCache(v);
		if ((v = d.credentials) !== undefined) out.credentials = toRequestCredentials(v);
		if ((v = d.duplex) !== undefined) out.duplex = toRequestDuplex(v);
		if ((v = d.headers) !== undefined) out.headers = convertHeadersInit(v, "RequestInit: headers");
		if ((v = d.integrity) !== undefined) out.integrity = web.toDOMString(v);
		if ((v = d.keepalive) !== undefined) out.keepalive = !!v;
		if ((v = d.method) !== undefined) out.method = web.toByteString(v);
		if ((v = d.mode) !== undefined) out.mode = toRequestMode(v);
		if ((v = d.priority) !== undefined) out.priority = toRequestPriority(v);
		if ((v = d.redirect) !== undefined) out.redirect = toRequestRedirect(v);
		if ((v = d.referrer) !== undefined) out.referrer = web.toUSVString(v);
		if ((v = d.referrerPolicy) !== undefined) out.referrerPolicy = toReferrerPolicy(v);
		if ((v = d.signal) !== undefined) {
			if (v !== null && !web.isAbortSignal(v)) throw new TypeError("RequestInit: signal is not of type 'AbortSignal'");
			out.signal = v;
		}
		if ((v = d.window) !== undefined) out.window = v;
		return out;
	}

	function Request(input, init = undefined) {
		web.requireNew(new.target, "Request");
		web.requireArgs(1, arguments.length, "Failed to construct 'Request'");
		var inputSlots = requestSlots.get(input);
		if (inputSlots === undefined) input = web.toUSVString(input);
		var opts = convertRequestInit(init);
		var initGiven = Object.keys(opts).length > 0;

		var request, fallbackMode = null, signal = null;
		if (inputSlots === undefined) {
			var parsed = parseURL(input);
			if (parsed === null) throw new TypeError("Failed to construct 'Request': Invalid URL '" + input + "' (relative URLs have no base here)");
			if (parsed.username !== "" || parsed.password !== "") {
				throw new TypeError("Failed to construct 'Request': the URL includes credentials");
			}
			request = newRequest(parsed.href);
			fallbackMode = "cors";
		} else {
			request = inputSlots.request;
			signal = inputSlots.signal;
		}
		if (opts.window !== undefined && opts.window !== null) throw new TypeError("Failed to construct 'Request': 'window' can only be null");
		request = copyRequest(request);
		if (initGiven) {
			if (request.mode === "navigate") request.mode = "same-origin";
			request.reloadNavigation = false;
			request.historyNavigation = false;
			request.referrer = "client";
			request.referrerPolicy = "";
			request.urlList = [currentURL(request)];
		}
		if ("referrer" in opts) {
			if (opts.referrer === "") {
				request.referrer = "no-referrer";
			} else {
				if (parseURL(opts.referrer) === null) throw new TypeError("Failed to construct 'Request': Invalid referrer URL");
				// Any URL's origin differs from the sandbox's opaque one, so
				// the referrer stays the client.
				request.referrer = "client";
			}
		}
		if ("referrerPolicy" in opts) request.referrerPolicy = opts.referrerPolicy;
		var mode = "mode" in opts ? opts.mode : fallbackMode;
		if (mode === "navigate") throw new TypeError("Failed to construct 'Request': mode can't be 'navigate'");
		if (mode !== null) request.mode = mode;
		if ("credentials" in opts) request.credentials = opts.credentials;
		if ("cache" in opts) request.cache = opts.cache;
		if (request.cache === "only-if-cached" && request.mode !== "same-origin") {
			throw new TypeError("Failed to construct 'Request': 'only-if-cached' can be set only with 'same-origin' mode");
		}
		if ("redirect" in opts) request.redirect = opts.redirect;
		if ("integrity" in opts) request.integrity = opts.integrity;
		if ("keepalive" in opts) request.keepalive = opts.keepalive;
		if ("method" in opts) {
			var method = opts.method;
			if (!isToken(method) || isForbiddenMethod(method)) {
				throw new TypeError("Failed to construct 'Request': '" + method + "' is not a valid HTTP method");
			}
			request.method = normalizeMethod(method);
		}
		if ("signal" in opts) signal = opts.signal;
		if ("priority" in opts) request.priority = opts.priority;

		var slots = { request: request, headers: null, signal: null };
		requestSlots.set(this, slots);
		slots.signal = abortSignalAny.call(AbortSignal, signal === null ? [] : [signal]);
		slots.headers = makeHeaders(request.headerList, "request");
		var hs = headersSlots.get(slots.headers);
		if (request.mode === "no-cors") {
			if (!isCorsSafelistedMethod(request.method)) {
				throw new TypeError("Failed to construct 'Request': '" + request.method + "' is unsupported in no-cors mode");
			}
			hs.guard = "request-no-cors";
		}
		if (initGiven) {
			var headers = "headers" in opts ? opts.headers : copyHeaderList(hs.hl);
			hs.hl.items = [];
			hs.hl.sorted = null;
			if (headers.items) headers.items.forEach(function (h) { appendHeader(hs, h[0], h[1]); });
			else fillHeaders(hs, headers);
		}

		var inputBody = inputSlots === undefined ? null : inputSlots.request.body;
		var hasInitBody = opts.body !== undefined && opts.body !== null;
		if ((hasInitBody || inputBody !== null) && (request.method === "GET" || request.method === "HEAD")) {
			throw new TypeError("Failed to construct 'Request': a request with a GET or HEAD method can't have a body");
		}
		var initBody = null;
		if (hasInitBody) {
			var bwt = extractBody(opts.body, request.keepalive);
			initBody = bwt.body;
			if (bwt.type !== null && !listContains(hs.hl, "Content-Type")) appendHeader(hs, "Content-Type", bwt.type);
		}
		var inputOrInitBody = initBody !== null ? initBody : inputBody;
		if (inputOrInitBody !== null && inputOrInitBody.source === null) {
			if (initBody !== null && !("duplex" in opts)) {
				throw new TypeError("Failed to construct 'Request': a ReadableStream body needs duplex: 'half'");
			}
			if (request.mode !== "same-origin" && request.mode !== "cors") {
				throw new TypeError("Failed to construct 'Request': a ReadableStream body needs 'same-origin' or 'cors' mode");
			}
		}
		var finalBody = inputOrInitBody;
		if (initBody === null && inputBody !== null) {
			if (unusable(inputBody)) throw new TypeError("Failed to construct 'Request': the input request's body has already been used");
			finalBody = {
				stream: inputBody.stream.pipeThrough(new TransformStream(web.dict({}), web.dict({}), web.dict({})), web.dict({})),
				source: inputBody.source, length: inputBody.length, bytes: inputBody.bytes
			};
		}
		request.body = finalBody;
	}
	web.iface(Request, "Request", 1);

	function makeRequestObject(request, guard, signal) {
		var r = Object.create(Request.prototype);
		requestSlots.set(r, { request: request, headers: makeHeaders(request.headerList, guard), signal: signal });
		return r;
	}

	function req(obj) { return web.brand(requestSlots, obj, "Request").request; }

	web.members(Request.prototype, {
		get method() { return req(this).method; },
		get url() { return req(this).urlList[0]; },
		get headers() { return web.brand(requestSlots, this, "Request").headers; },
		get destination() {
			req(this);
			return "";
		},
		get referrer() {
			var r = req(this).referrer;
			return r === "no-referrer" ? "" : r === "client" ? "about:client" : r;
		},
		get referrerPolicy() { return req(this).referrerPolicy; },
		get mode() { return req(this).mode; },
		get credentials() { return req(this).credentials; },
		get cache() { return req(this).cache; },
		get redirect() { return req(this).redirect; },
		get integrity() { return req(this).integrity; },
		get keepalive() { return req(this).keepalive; },
		get isReloadNavigation() { return req(this).reloadNavigation; },
		get isHistoryNavigation() { return req(this).historyNavigation; },
		get signal() { return web.brand(requestSlots, this, "Request").signal; },
		get duplex() {
			req(this);
			return "half";
		},
		clone() {
			var s = web.brand(requestSlots, this, "Request");
			if (unusable(s.request.body)) throw new TypeError("Failed to execute 'clone' on 'Request': the body has already been used");
			var signal = abortSignalAny.call(AbortSignal, [s.signal]);
			return makeRequestObject(cloneRequest(s.request), headersSlots.get(s.headers).guard, signal);
		}
	});
	bodyMixin(Request.prototype, function (obj) {
		var r = req(obj);
		return { body: r.body, headerList: r.headerList };
	});
	web.expose("Request", Request);

	// --- Response ---

	var responseSlots = new WeakMap(); // Response → { response, headers }
	var nullBodyStatus = [101, 103, 204, 205, 304];
	var redirectStatus = [301, 302, 303, 307, 308];

	// A response record has no prototype, as it passes through promises: no
	// Object.prototype.then can make it a thenable.
	function newResponse() {
		return web.dict({ type: "default", urlList: [], status: 200, statusText: "", headerList: newHeaderList(), body: null });
	}

	function networkError(message) {
		var r = newResponse();
		r.type = "error";
		r.status = 0;
		r.message = message;
		return r;
	}

	function cloneResponse(r) {
		var c = Object.create(null);
		Object.keys(r).forEach(function (k) { c[k] = r[k]; });
		c.urlList = r.urlList.slice();
		c.headerList = copyHeaderList(r.headerList);
		c.body = r.body === null ? null : cloneBody(r.body);
		c.release = null;
		return c;
	}

	function makeResponseObject(response, guard) {
		var r = Object.create(Response.prototype);
		responseSlots.set(r, { response: response, headers: makeHeaders(response.headerList, guard) });
		return r;
	}

	// toUnsignedShort is WebIDL's unsigned short (no [EnforceRange]).
	function toUnsignedShort(v) {
		var x = +v;
		if (!isFinite(x)) return 0;
		x = Math.trunc(x) % 65536;
		return x < 0 ? x + 65536 : x + 0;
	}

	function convertResponseInit(init) {
		var d = web.toDictionary(init, "ResponseInit");
		var out = {}, v;
		if ((v = d.headers) !== undefined) out.headers = convertHeadersInit(v, "ResponseInit: headers");
		out.status = (v = d.status) === undefined ? 200 : toUnsignedShort(v);
		out.statusText = (v = d.statusText) === undefined ? "" : web.toByteString(v);
		return out;
	}

	// initializeResponse is "initialize a response".
	function initializeResponse(slots, init, bwt) {
		if (init.status < 200 || init.status > 599) {
			throw new RangeError("Failed to construct 'Response': the status (" + init.status + ") is outside the range [200, 599]");
		}
		if (init.statusText !== "" && !/^[\t\x20-\x7E\x80-\xFF]*$/.test(init.statusText)) {
			throw new TypeError("Failed to construct 'Response': invalid statusText");
		}
		var response = slots.response;
		response.status = init.status;
		response.statusText = init.statusText;
		if (init.headers !== undefined) fillHeaders(headersSlots.get(slots.headers), init.headers);
		if (bwt !== null) {
			if (nullBodyStatus.indexOf(response.status) >= 0) {
				throw new TypeError("Failed to construct 'Response': a response with a null body status can't have a body");
			}
			response.body = bwt.body;
			if (bwt.type !== null && !listContains(response.headerList, "Content-Type")) {
				listAppend(response.headerList, "Content-Type", bwt.type);
			}
		}
	}

	function Response(body = null, init = undefined) {
		web.requireNew(new.target, "Response");
		var b = body === null ? null : convertBodyInit(body);
		var ri = convertResponseInit(init);
		var response = newResponse();
		var slots = { response: response, headers: makeHeaders(response.headerList, "response") };
		responseSlots.set(this, slots);
		initializeResponse(slots, ri, b === null ? null : extractBody(b, false));
	}
	web.iface(Response, "Response", 0);

	web.members(Response, {
		error() { return makeResponseObject(networkError(), "immutable"); },
		redirect(url, status = 302) {
			web.requireArgs(1, arguments.length, "Failed to execute 'redirect' on 'Response'");
			url = web.toUSVString(url);
			status = toUnsignedShort(status);
			var parsed = parseURL(url);
			if (parsed === null) throw new TypeError("Failed to execute 'redirect' on 'Response': Invalid URL '" + url + "'");
			if (redirectStatus.indexOf(status) < 0) throw new RangeError("Failed to execute 'redirect' on 'Response': invalid redirect status " + status);
			var response = newResponse();
			var r = makeResponseObject(response, "immutable");
			response.status = status;
			listAppend(response.headerList, "Location", parsed.href);
			return r;
		},
		json(data, init = undefined) {
			web.requireArgs(1, arguments.length, "Failed to execute 'json' on 'Response'");
			var ri = convertResponseInit(init);
			var text = JSON.stringify(data);
			if (text === undefined) throw new TypeError("Failed to execute 'json' on 'Response': the data is not JSON-serializable");
			var r = makeResponseObject(newResponse(), "response");
			initializeResponse(responseSlots.get(r), ri, { body: bytesBody(web.utf8Encode(text)), type: "application/json" });
			return r;
		}
	});

	function res(obj) { return web.brand(responseSlots, obj, "Response").response; }

	web.members(Response.prototype, {
		get type() { return res(this).type; },
		get url() {
			var list = res(this).urlList;
			return list.length === 0 ? "" : withoutFragment(list[list.length - 1]);
		},
		get redirected() { return res(this).urlList.length > 1; },
		get status() { return res(this).status; },
		get ok() {
			var s = res(this).status;
			return s >= 200 && s <= 299;
		},
		get statusText() { return res(this).statusText; },
		get headers() { return web.brand(responseSlots, this, "Response").headers; },
		clone() {
			var s = web.brand(responseSlots, this, "Response");
			if (unusable(s.response.body)) throw new TypeError("Failed to execute 'clone' on 'Response': the body has already been used");
			return makeResponseObject(cloneResponse(s.response), headersSlots.get(s.headers).guard);
		}
	});
	bodyMixin(Response.prototype, function (obj) {
		var r = res(obj);
		return { body: r.body, headerList: r.headerList };
	});
	web.expose("Response", Response);

	// --- Go-backed bodies ---

	// Bodies and uploads Go is still streaming, by fetch id. Go calls
	// __arclamp_body_wake(id) when a body has new bytes, has ended or failed,
	// and __arclamp_upload_wake(id) when an upload has room again or Go is
	// done with it.
	var bodies = Object.create(null);
	var uploads = Object.create(null);

	// A response body stream keeps the fetch's signal (a dependent one, which
	// its source holds only weakly) for as long as an abort could error it.
	var keeps = new WeakMap();
	Object.defineProperty(G, "__arclamp_body_wake", {
		value: function (id) {
			var b = bodies[id];
			if (b) b.wake();
		}
	});
	Object.defineProperty(G, "__arclamp_upload_wake", {
		value: function (id) {
			var u = uploads[id];
			if (u) u.wake();
		}
	});

	// goBody is the body for fetch id's response: a byte stream whose pull()
	// reads what Go holds (into a BYOB request's view when there is one) or
	// waits for a wake. At a 64 KiB high-water mark a small body moves into
	// JS, and Go lets go of it, whether or not anything reads it. keep is held
	// for as long as Go streams (the fetch's abort signal).
	function goBody(id, keep) {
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

		var stream = new ReadableStream(web.dict({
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
		}), web.dict({ highWaterMark: CHUNK }));
		bodies[id] = { wake: function () { if (waiting) waiting(); }, keep: keep };
		return {
			body: { stream: stream, source: null, length: null, bytes: null },
			// release lets go of Go's side of a body nothing will read.
			release: function () {
				if (finished) return;
				finish();
				bodyCancel(id);
			},
			// abort is "abort fetch" for the body: it errors the stream if it is
			// still readable (no-op otherwise) and forgets Go's side, which the
			// fetch's abort has already let go.
			abort: function (reason) {
				if (finished) return;
				finish();
				controller.error(reason);
			}
		};
	}

	// startUpload streams a request body to Go's upload for fetch id, through
	// reader (the body stream's, taken before the fetch started): a chunk at
	// a time, at most 64 KiB of it per Go wake, so a fast stream to a fast
	// server still yields to the event loop between them, and not while Go's
	// buffer is full or its fetch is still queued. A chunk that isn't a
	// Uint8Array, or the stream erroring, fails the request.
	function startUpload(id, reader) {
		var done = false;
		var u = web.dict({ wake: function () {} });
		uploads[id] = u;

		function end(msg) {
			if (done) return;
			done = true;
			delete uploads[id];
			uploadEnd(id, msg);
		}

		// stop gives the upload up (its fetch was aborted): the stream is
		// cancelled with reason, and Go has let go already.
		u.stop = function (reason) {
			if (done) return;
			done = true;
			delete uploads[id];
			reader.cancel(reason).catch(function () {});
		};

		// write hands Go the next piece of chunk from offset off, and returns
		// the offset to go on from at Go's next wake, or null if Go is done
		// with the upload.
		function write(chunk, off) {
			var n = Math.min(CHUNK, chunk.length - off);
			new Uint8Array(scratch, 0, n).set(chunk.subarray(off, off + n));
			var r = uploadWrite(id, scratch, n);
			if (r < 0) return null;
			return r === 0 ? off : off + n; // 0: it took nothing, the fetch is queued
		}

		function next() {
			reader.read().then(function (r) {
				if (done) return;
				if (r === null || typeof r !== "object") {
					end("the request body stream gave a malformed read result");
					return;
				}
				if (r.done) {
					end("");
					return;
				}
				if (!isUint8Array(r.value)) {
					end("a request body chunk isn't a Uint8Array");
					reader.cancel(new TypeError("a request body chunk isn't a Uint8Array")).catch(function () {});
					return;
				}
				send(r.value, 0);
			}, function (e) {
				end("the request body stream errored: " + String(e && e.message !== undefined ? e.message : e));
			});
		}

		function send(chunk, off) {
			if (done) return;
			var r = write(chunk, off);
			if (r === null) {
				// Go stopped reading: the request is over.
				done = true;
				delete uploads[id];
				reader.cancel().catch(function () {});
				return;
			}
			u.wake = function () {
				u.wake = function () {};
				if (r < chunk.length) send(chunk, r);
				else next();
			};
		}

		next();
		return u;
	}

	// --- the fetch algorithm ---

	// A fetch controller: the Go fetch id of the hop in flight, the body
	// that streams from Go, and whether it was aborted.
	function newController() {
		return { aborted: false, id: null, goBody: null, upload: null };
	}

	function abortController(c, reason) {
		if (c.aborted) return;
		c.aborted = true;
		if (c.id !== null) fetchAbort(c.id);
		if (c.goBody) c.goBody.abort(reason);
	}

	var badPorts = [
		0, 1, 7, 9, 11, 13, 15, 17, 19, 20, 21, 22, 23, 25, 37, 42, 43, 53, 69, 77, 79, 87, 95, 101, 102, 103,
		104, 109, 110, 111, 113, 115, 117, 119, 123, 135, 137, 139, 143, 161, 179, 389, 427, 465, 512, 513,
		514, 515, 526, 530, 531, 532, 540, 548, 554, 556, 563, 587, 601, 636, 989, 990, 993, 995, 1719, 1720,
		1723, 2049, 3659, 4045, 4190, 5060, 5061, 6000, 6566, 6665, 6666, 6667, 6668, 6669, 6679, 6697, 10080
	];

	function isHTTPScheme(protocol) { return protocol === "http:" || protocol === "https:"; }

	// topFetch is "fetch" for a request: a promise for its response (a
	// network error rather than a rejection).
	function topFetch(request, controller) {
		if (!listContains(request.headerList, "Accept")) listAppend(request.headerList, "Accept", "*/*");
		// No locale to name, so any language (as Deno and Node have it).
		if (!listContains(request.headerList, "Accept-Language")) listAppend(request.headerList, "Accept-Language", "*");
		return mainFetch(request, controller, false).catch(function (e) {
			return networkError(e && e.message !== undefined ? e.message : String(e));
		});
	}

	function mainFetch(request, controller, recursive) {
		var url = parseURL(currentURL(request));
		if (isHTTPScheme(url.protocol) && badPorts.indexOf(url.port === "" ? -1 : Number(url.port)) >= 0) {
			return Promise.resolve(networkError("port " + url.port + " is blocked"));
		}
		return schemeFetch(request, url, controller).then(function (response) {
			if (recursive || response.type === "error") return response;
			if (response.urlList.length === 0) response.urlList = request.urlList.slice();
			if (response.body !== null && (request.method === "HEAD" || request.method === "CONNECT" ||
				nullBodyStatus.indexOf(response.status) >= 0)) {
				releaseBody(response);
				response.body = null;
			}
			if (request.integrity === "") return response;
			var read = response.body === null ? Promise.resolve(web.dict({ bytes: new Uint8Array(0) })) : fullyRead(response.body.stream);
			return read.then(function (read) {
				if (!bytesMatchIntegrity(read.bytes, request.integrity)) return networkError("the response doesn't match its integrity metadata");
				response.body = bytesBody(read.bytes);
				return response;
			}, function (e) {
				return networkError(e && e.message !== undefined ? e.message : String(e));
			});
		});
	}

	function releaseBody(response) {
		if (response.release) {
			response.release();
			response.release = null;
		} else if (response.body !== null && readable(response.body.stream) && !response.body.stream.locked) {
			response.body.stream.cancel().catch(function () {});
		}
	}

	function schemeFetch(request, url, controller) {
		var response;
		switch (url.protocol) {
		case "about:":
			if (url.pathname !== "blank") return Promise.resolve(networkError("about: URLs other than about:blank can't be fetched"));
			response = newResponse();
			response.type = "basic";
			response.statusText = "OK";
			listAppend(response.headerList, "Content-Type", "text/html;charset=utf-8");
			response.body = bytesBody(new Uint8Array(0));
			return Promise.resolve(response);
		case "data:":
			var data = processDataURL(url.href);
			if (data === null) return Promise.resolve(networkError("invalid data: URL"));
			response = newResponse();
			response.type = "basic";
			response.statusText = "OK";
			listAppend(response.headerList, "Content-Type", serializeMimeType(data.mime));
			response.body = bytesBody(data.body);
			return Promise.resolve(response);
		case "http:":
		case "https:":
			return httpFetch(request, controller);
		}
		// blob: URLs (there is no blob URL store), file: URLs and other
		// schemes are network errors.
		return Promise.resolve(networkError(url.protocol + " URLs can't be fetched"));
	}

	function httpFetch(request, controller) {
		return httpNetworkOrCacheFetch(request, controller, false).then(function (response) {
			if (response.type === "error" || redirectStatus.indexOf(response.status) < 0) return response;
			switch (request.redirect) {
			case "error":
				releaseBody(response);
				return networkError("the response redirected, and the request's redirect mode is 'error'");
			case "manual":
				releaseBody(response);
				var opaque = newResponse();
				opaque.type = "opaqueredirect";
				opaque.status = 0;
				opaque.urlList = request.urlList.slice();
				return opaque;
			}
			return httpRedirectFetch(request, response, controller);
		});
	}

	// locationURL is a response's "location URL": null without a Location
	// header, false if it isn't a URL, else the URL's href.
	function locationURL(response, requestFragment) {
		var values = response.headerList.items.filter(function (h) { return asciiLower(h[0]) === "location"; });
		if (values.length === 0) return null;
		if (values.length > 1) return false;
		// Bytes past ASCII are percent-encoded as they are (as browsers do),
		// so a UTF-8 Location reaches the URL parser intact.
		var value = values[0][1].replace(/[\x80-\xFF]/g, function (c) {
			return "%" + c.charCodeAt(0).toString(16).toUpperCase();
		});
		var loc = parseURL(value, response.baseURL);
		if (loc === null) return false;
		var href = loc.href;
		if (fragmentOf(href) === null && requestFragment !== null) href += "#" + requestFragment;
		return href;
	}

	var requestBodyHeaders = ["Content-Encoding", "Content-Language", "Content-Location", "Content-Type"];

	function httpRedirectFetch(request, response, controller) {
		var loc = locationURL(response, fragmentOf(currentURL(request)));
		if (loc === null) return response;
		releaseBody(response);
		if (loc === false) return networkError("the redirect's Location isn't a valid URL");
		var locURL = parseURL(loc);
		if (!isHTTPScheme(locURL.protocol)) return networkError("redirect to a non-HTTP(S) URL");
		if (request.redirectCount === 20) return networkError("too many redirects");
		request.redirectCount++;
		if (response.status !== 303 && request.body !== null && request.body.source === null) {
			return networkError("a request with a ReadableStream body can't follow a redirect");
		}
		if (((response.status === 301 || response.status === 302) && request.method === "POST") ||
			(response.status === 303 && request.method !== "GET" && request.method !== "HEAD")) {
			request.method = "GET";
			request.body = null;
			requestBodyHeaders.forEach(function (n) { listDelete(request.headerList, n); });
		}
		if (originOf(parseURL(currentURL(request))) !== originOf(locURL)) listDelete(request.headerList, "Authorization");
		if (request.body !== null) request.body = bytesBody(request.body.bytes, request.body.source);
		request.urlList.push(loc);
		return mainFetch(request, controller, true);
	}

	function httpNetworkOrCacheFetch(request, controller, newConnection) {
		var hl = copyHeaderList(request.headerList);
		var cache = request.cache;
		// (Go keeps the 64 KiB quota on keepalive bodies in flight.)
		if (cache === "default" && ["If-Modified-Since", "If-None-Match", "If-Unmodified-Since", "If-Match", "If-Range"].some(function (n) {
			return listContains(hl, n);
		})) {
			cache = "no-store";
		}
		if (cache === "no-cache" && !request.preventNoCacheModification && !listContains(hl, "Cache-Control")) {
			listAppend(hl, "Cache-Control", "max-age=0");
		}
		if (cache === "no-store" || cache === "reload") {
			if (!listContains(hl, "Pragma")) listAppend(hl, "Pragma", "no-cache");
			if (!listContains(hl, "Cache-Control")) listAppend(hl, "Cache-Control", "no-cache");
		}
		if (listContains(hl, "Range")) listAppend(hl, "Accept-Encoding", "identity");
		// There is no HTTP cache, so nothing is ever cached.
		if (cache === "only-if-cached") return Promise.resolve(networkError("'only-if-cached': nothing is cached"));
		return httpNetworkFetch(request, hl, controller, newConnection).then(function (response) {
			if (response.status === 421 && !newConnection && (request.body === null || request.body.source !== null)) {
				releaseBody(response);
				if (controller.aborted) return networkError("aborted");
				return httpNetworkOrCacheFetch(request, controller, true);
			}
			return response;
		});
	}

	// httpNetworkFetch makes one HTTP request through Go. A body with a
	// source is read and sent whole (or its bytes are sent again, for a 421
	// retry); a stream body streams.
	function httpNetworkFetch(request, hl, controller, newConnection) {
		var body = request.body;
		var ready = body === null || body.source === null ? Promise.resolve(null) :
			unusable(body) ? Promise.resolve(web.dict({ bytes: body.bytes })) : fullyRead(body.stream);
		return ready.then(function (read) {
			if (controller.aborted) return networkError("aborted");
			var payload = null, reader = null;
			if (read !== null) {
				payload = new SharedArrayBuffer(read.bytes.length);
				new Uint8Array(payload).set(read.bytes);
			} else if (body !== null) {
				// The stream is the shader's own: its reader comes first, so
				// one locked since fails here, before Go starts anything.
				try {
					reader = body.stream.getReader();
				} catch (e) {
					return networkError("the request body stream is locked");
				}
				payload = true;
			}
			var flat = [];
			hl.items.forEach(function (h) { flat.push(h[0], h[1]); });
			var url = currentURL(request);
			var h;
			try {
				h = fetchBridge({
					url: withoutFragment(url), method: request.method, headers: flat, body: payload,
					keepalive: request.keepalive, fresh: newConnection
				});
			} catch (e) {
				if (reader !== null) reader.cancel(e).catch(function () {});
				return networkError(e && e.message !== undefined ? e.message : String(e));
			}
			controller.id = h.id;
			if (reader !== null) controller.upload = startUpload(h.id, reader);
			return h.response.then(function (text) {
				var meta = JSON.parse(text);
				var response = newResponse();
				response.type = "basic";
				response.status = meta.status;
				response.statusText = meta.statusText;
				for (var i = 0; i + 1 < meta.headers.length; i += 2) response.headerList.items.push([meta.headers[i], meta.headers[i + 1]]);
				response.baseURL = url;
				var gb = goBody(h.id, controller.keep);
				response.body = gb.body;
				response.release = gb.release;
				controller.goBody = gb;
				return response;
			}, function (msg) {
				return networkError(String(msg));
			});
		});
	}

	// --- data: URLs ---

	function percentDecodeString(s) {
		var bytes = web.utf8Encode(s), out = new Uint8Array(bytes.length), n = 0;
		for (var i = 0; i < bytes.length; i++) {
			var b = bytes[i];
			if (b === 37 && i + 2 < bytes.length && isHex(bytes[i + 1]) && isHex(bytes[i + 2])) {
				out[n++] = parseInt(String.fromCharCode(bytes[i + 1], bytes[i + 2]), 16);
				i += 2;
			} else {
				out[n++] = b;
			}
		}
		return out.subarray(0, n);
	}

	function isHex(b) { return (b >= 48 && b <= 57) || (b >= 65 && b <= 70) || (b >= 97 && b <= 102); }

	var base64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";

	// forgivingBase64Decode is the Infra Standard's, or null for failure.
	function forgivingBase64Decode(s) {
		s = s.replace(/[\t\n\f\r ]/g, "");
		if (s.length % 4 === 0) s = s.replace(/==?$/, "");
		if (s.length % 4 === 1 || /[^+/0-9A-Za-z]/.test(s)) return null;
		var out = new Uint8Array(Math.floor(s.length * 3 / 4)), n = 0, buffer = 0, bits = 0;
		for (var i = 0; i < s.length; i++) {
			buffer = buffer << 6 | base64Alphabet.indexOf(s[i]);
			bits += 6;
			if (bits >= 8) {
				bits -= 8;
				out[n++] = buffer >> bits & 0xFF;
			}
		}
		return out.subarray(0, n);
	}

	function latin1(bytes) {
		var s = "";
		for (var i = 0; i < bytes.length; i += 8192) s += String.fromCharCode.apply(null, bytes.subarray(i, i + 8192));
		return s;
	}

	// processDataURL is the data: URL processor: { mime, body }, or null.
	function processDataURL(href) {
		var input = withoutFragment(href).slice(5);
		var comma = input.indexOf(",");
		if (comma < 0) return null;
		var mimeType = input.slice(0, comma).replace(/^[\t\n\f\r ]+|[\t\n\f\r ]+$/g, "");
		var body = percentDecodeString(input.slice(comma + 1));
		var m = /;[ ]*base64$/i.exec(mimeType);
		if (m) {
			body = forgivingBase64Decode(latin1(body));
			if (body === null) return null;
			mimeType = mimeType.slice(0, m.index);
		}
		if (mimeType[0] === ";") mimeType = "text/plain" + mimeType;
		var mime = parseMimeType(mimeType);
		if (mime === null) mime = { type: "text", subtype: "plain", params: [["charset", "US-ASCII"]] };
		return { mime: mime, body: new Uint8Array(body) };
	}

	// --- Subresource Integrity ---

	var sriAlgorithms = ["sha256", "sha384", "sha512"];

	// bytesMatchIntegrity is SRI's "do bytes match metadataList".
	function bytesMatchIntegrity(bytes, metadata) {
		var parsed = [];
		metadata.split(/[\t\n\f\r ]+/).forEach(function (item) {
			if (item === "") return;
			var expression = item.split("?")[0];
			var dash = expression.indexOf("-");
			var alg = dash < 0 ? expression : expression.slice(0, dash);
			var value = dash < 0 ? "" : expression.slice(dash + 1);
			alg = asciiLower(alg);
			if (sriAlgorithms.indexOf(alg) < 0) return;
			parsed.push({ alg: alg, val: value });
		});
		if (parsed.length === 0) return true;
		var strongest = parsed.reduce(function (a, m) { return sriAlgorithms.indexOf(m.alg) > a ? sriAlgorithms.indexOf(m.alg) : a; }, -1);
		var buf = new SharedArrayBuffer(Math.max(bytes.length, 1));
		new Uint8Array(buf).set(bytes);
		var actual = {};
		return parsed.some(function (m) {
			if (sriAlgorithms.indexOf(m.alg) !== strongest) return false;
			if (!(m.alg in actual)) actual[m.alg] = digest(m.alg, buf, bytes.length);
			// base64url and missing padding match too, as browsers have it.
			var expected = m.val.replace(/-/g, "+").replace(/_/g, "/");
			return actual[m.alg].replace(/=+$/, "") === expected.replace(/=+$/, "");
		});
	}

	// --- fetch() ---

	web.members(G, {
		fetch(input, init = undefined) {
			var argc = arguments.length;
			return new Promise(function (resolve, reject) {
				web.requireArgs(1, argc, "Failed to execute 'fetch'");
				var requestObject = new Request(input, init);
				var rs = requestSlots.get(requestObject);
				var request = rs.request;
				var signal = web.signalState(rs.signal);
				var responseObject = null, locallyAborted = false;
				var controller = newController();
				// Go's side holds keep while it streams, so an abort can still
				// reach a body nothing else holds.
				controller.keep = rs.signal;

				function abortCall(error) {
					reject(error);
					if (request.body !== null && readable(request.body.stream)) {
						if (controller.upload) controller.upload.stop(error);
						else if (!request.body.stream.locked) request.body.stream.cancel(error).catch(function () {});
					}
					if (responseObject === null) return;
					var body = responseSlots.get(responseObject).response.body;
					if (body !== null) errorStream(body.stream, error);
				}

				if (signal.aborted) {
					abortCall(signal.reason);
					return;
				}
				var removeAbort = web.addAbortAlgorithm(rs.signal, function () {
					locallyAborted = true;
					abortController(controller, signal.reason);
					abortCall(signal.reason);
				});
				topFetch(request, controller).then(function (response) {
					if (locallyAborted) return;
					if (response.type === "error") {
						removeAbort();
						reject(new TypeError("fetch failed" + (response.message ? ": " + response.message : "")));
						return;
					}
					if (response.body === null) removeAbort();
					// The signal lives as long as what its abort would error.
					else keeps.set(response.body.stream, rs.signal);
					response.keep = rs.signal;
					responseObject = makeResponseObject(response, "immutable");
					resolve(responseObject);
				});
			});
		}
	});
})();
