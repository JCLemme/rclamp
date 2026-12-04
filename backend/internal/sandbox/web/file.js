// Blob and File (W3C File API) for the sandbox's web platform layer. A Blob
// holds its bytes in a private Uint8Array; slices share it, since blobs are
// immutable. Runs after dom.js, streams.js and encoding.js.
(function () {
	"use strict";

	var G = globalThis;
	var web = G.__arclamp_web;
	var ReadableStream = G.ReadableStream;
	var TextDecoderStream = G.TextDecoderStream;

	var blobs = new WeakMap(); // Blob → { bytes, type }
	var files = new WeakMap(); // File → { name, lastModified }

	var CHUNK = 64 * 1024;

	// isBufferSource is whether v converts to a BufferSource: an ArrayBuffer
	// or a view of one. A SharedArrayBuffer (or a view of one) would too, but
	// as a TypeError, since BufferSource isn't [AllowShared].
	function isBufferSource(v) {
		var shared = v instanceof SharedArrayBuffer || (ArrayBuffer.isView(v) && v.buffer instanceof SharedArrayBuffer);
		if (shared) throw new TypeError("A SharedArrayBuffer can't be used as a BufferSource");
		return v instanceof ArrayBuffer || ArrayBuffer.isView(v);
	}

	// bufferSourceCopy is "get a copy of the bytes held by the buffer
	// source", or null if v isn't one. A detached buffer holds none.
	function bufferSourceCopy(v) {
		if (!(v instanceof ArrayBuffer || ArrayBuffer.isView(v))) return null;
		try {
			return ArrayBuffer.isView(v) ? new Uint8Array(v.buffer.slice(v.byteOffset, v.byteOffset + v.byteLength)) : new Uint8Array(v.slice(0));
		} catch (e) {
			return new Uint8Array(0);
		}
	}

	// convertLineEndingsToNative: the platform's newline is LF.
	function nativeLineEndings(s) {
		return s.replace(/\r\n|\r/g, "\n");
	}

	// normalizeType is the constructor's and slice()'s type rule: "" if
	// anything is outside U+0020-U+007E, else ASCII-lowercased.
	function normalizeType(t) {
		if (/[^\x20-\x7E]/.test(t)) return "";
		return t.replace(/[A-Z]/g, function (c) { return c.toLowerCase(); });
	}

	function concat(parts, total) {
		var out = new Uint8Array(total), off = 0;
		for (var i = 0; i < parts.length; i++) {
			out.set(parts[i], off);
			off += parts[i].length;
		}
		return out;
	}

	// blobParts converts and processes a sequence<BlobPart>: each item is a
	// Blob, a BufferSource, or else a USVString, converted in order.
	function processBlobParts(parts, endings) {
		var chunks = [], total = 0;
		parts.forEach(function (p) {
			var bytes;
			if (blobs.has(p)) {
				bytes = blobs.get(p).bytes;
			} else if ((bytes = bufferSourceCopy(p)) === null) {
				var s = p;
				if (endings === "native") s = nativeLineEndings(s);
				bytes = web.utf8Encode(s);
			}
			chunks.push(bytes);
			total += bytes.length;
		});
		return concat(chunks, total);
	}

	function convertParts(blobParts, what) {
		if (blobParts === undefined) return [];
		return web.toSequence(blobParts, what, function (p) {
			if (blobs.has(p) || isBufferSource(p)) return p;
			return web.toUSVString(p);
		});
	}

	function blobBag(options, what) {
		var o = web.toDictionary(options, what);
		var endings = o.endings === undefined ? "transparent" : web.toDOMString(o.endings);
		if (endings !== "transparent" && endings !== "native") {
			throw new TypeError(what + ": '" + endings + "' is not a valid value for enumeration EndingType");
		}
		return { dict: o, endings: endings, type: o.type === undefined ? "" : web.toDOMString(o.type) };
	}

	function Blob(blobParts = undefined, options = undefined) {
		web.requireNew(new.target, "Blob");
		var parts = convertParts(blobParts, "Failed to construct 'Blob': parameter 1");
		var bag = blobBag(options, "BlobPropertyBag");
		blobs.set(this, { bytes: processBlobParts(parts, bag.endings), type: normalizeType(bag.type) });
	}
	web.iface(Blob, "Blob", 0);

	// [Clamp] long long, or null for undefined.
	function clampLongLong(v) {
		if (v === undefined) return null;
		var x = +v;
		if (isNaN(x)) return 0;
		x = Math.min(Math.max(x, -Number.MAX_SAFE_INTEGER), Number.MAX_SAFE_INTEGER);
		var r = Math.round(x);
		if (Math.abs(x - Math.trunc(x)) === 0.5 && r % 2 !== 0) r -= 1; // ties to even
		return r + 0;
	}

	function makeBlob(bytes, type, proto) {
		var b = Object.create(proto || Blob.prototype);
		blobs.set(b, { bytes: bytes, type: type });
		return b;
	}

	function blobStream(bytes) {
		var offset = 0;
		return new ReadableStream(web.dict({
			type: "bytes",
			pull: function (c) {
				if (offset >= bytes.length) {
					c.close();
					if (c.byobRequest) c.byobRequest.respond(0);
					return;
				}
				var n = Math.min(CHUNK, bytes.length - offset);
				c.enqueue(bytes.slice(offset, offset + n));
				offset += n;
			}
		}), web.dict({}));
	}

	web.members(Blob.prototype, {
		get size() { return web.brand(blobs, this, "Blob").bytes.length; },
		get type() { return web.brand(blobs, this, "Blob").type; },
		slice(start = undefined, end = undefined, contentType = undefined) {
			var s = web.brand(blobs, this, "Blob");
			var relStart = clampLongLong(start), relEnd = clampLongLong(end);
			var ct = contentType === undefined ? null : web.toDOMString(contentType);
			var size = s.bytes.length;
			relStart = relStart === null ? 0 : relStart < 0 ? Math.max(size + relStart, 0) : Math.min(relStart, size);
			relEnd = relEnd === null ? size : relEnd < 0 ? Math.max(size + relEnd, 0) : Math.min(relEnd, size);
			var span = Math.max(relEnd - relStart, 0);
			return makeBlob(s.bytes.subarray(relStart, relStart + span), ct === null ? "" : normalizeType(ct));
		},
		stream() { return blobStream(web.brand(blobs, this, "Blob").bytes); },
		text() {
			try {
				var bytes = web.brand(blobs, this, "Blob").bytes;
				return Promise.resolve().then(function () { return web.utf8Decode(bytes); });
			} catch (e) {
				return Promise.reject(e);
			}
		},
		arrayBuffer() {
			try {
				var bytes = web.brand(blobs, this, "Blob").bytes;
				return Promise.resolve().then(function () { return bytes.slice().buffer; });
			} catch (e) {
				return Promise.reject(e);
			}
		},
		textStream() {
			return blobStream(web.brand(blobs, this, "Blob").bytes).pipeThrough(new TextDecoderStream(), web.dict({}));
		},
		bytes() {
			try {
				var bytes = web.brand(blobs, this, "Blob").bytes;
				return Promise.resolve().then(function () { return bytes.slice(); });
			} catch (e) {
				return Promise.reject(e);
			}
		}
	});
	web.expose("Blob", Blob);

	// long long conversion (no [EnforceRange]): ToNumber, NaN/Infinity to 0,
	// truncated, wrapped into the signed 64-bit range.
	function toLongLong(v) {
		var x = +v;
		if (!isFinite(x)) return 0;
		x = Math.trunc(x);
		if (Math.abs(x) <= Number.MAX_SAFE_INTEGER) return x + 0;
		var m = x % 18446744073709551616;
		if (m >= 9223372036854775808) m -= 18446744073709551616;
		if (m < -9223372036854775808) m += 18446744073709551616;
		return m;
	}

	function File(fileBits, fileName, options = undefined) {
		web.requireNew(new.target, "File");
		web.requireArgs(2, arguments.length, "Failed to construct 'File'");
		var parts = convertParts(fileBits, "Failed to construct 'File': parameter 1");
		var name = web.toUSVString(fileName);
		var bag = blobBag(options, "FilePropertyBag");
		var lastModified = bag.dict.lastModified === undefined ? Date.now() : toLongLong(bag.dict.lastModified);
		blobs.set(this, { bytes: processBlobParts(parts, bag.endings), type: normalizeType(bag.type) });
		files.set(this, { name: name, lastModified: lastModified });
	}
	File.prototype = Object.create(Blob.prototype, {
		constructor: { value: File, writable: true, configurable: true }
	});
	Object.setPrototypeOf(File, Blob);
	web.iface(File, "File", 2);
	web.members(File.prototype, {
		get name() { return web.brand(files, this, "File").name; },
		get lastModified() { return web.brand(files, this, "File").lastModified; }
	});
	web.expose("File", File);

	// For fetch.js and formdata.js.
	web.isBufferSource = isBufferSource;
	web.bufferSourceCopy = bufferSourceCopy;
	web.isBlob = function (v) { return blobs.has(v); };
	web.isFile = function (v) { return files.has(v); };
	web.blobBytes = function (b) { return blobs.get(b).bytes; };
	web.blobType = function (b) { return blobs.get(b).type; };
	web.makeBlob = function (bytes, type) { return makeBlob(bytes, normalizeType(type)); };
	web.makeFile = function (bytes, name, type, lastModified) {
		var f = makeBlob(bytes, normalizeType(type), File.prototype);
		files.set(f, { name: name, lastModified: lastModified === undefined ? Date.now() : lastModified });
		return f;
	};
	web.fileName = function (f) { return files.get(f).name; };
	web.fileLastModified = function (f) { return files.get(f).lastModified; };
	web.blobStream = function (b) { return blobStream(blobs.get(b).bytes); };
})();
