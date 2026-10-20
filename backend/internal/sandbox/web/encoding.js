// TextEncoder, TextDecoder, TextEncoderStream and TextDecoderStream (WHATWG
// Encoding Standard) for the sandbox's web platform layer. Encoding to UTF-8
// happens here; decoding, for every encoding the standard defines, happens in
// Go (encoding.go) over a decoder state this file keeps per decoder. Runs
// after dom.js and streams.js.
(function () {
	"use strict";

	var G = globalThis;
	var web = G.__arclamp_web;
	var encodingName = G.__arclamp_encoding_name;
	var textDecode = G.__arclamp_text_decode;
	var TransformStream = G.TransformStream;

	// --- UTF-8 encoding ---

	// utf8Encode encodes a well-formed string.
	function utf8Encode(str) {
		var n = 0, i, c;
		for (i = 0; i < str.length; i++) {
			c = str.charCodeAt(i);
			if (c < 0x80) n += 1;
			else if (c < 0x800) n += 2;
			else if (c >= 0xD800 && c <= 0xDBFF) { n += 4; i++; }
			else n += 3;
		}
		var out = new Uint8Array(n), j = 0;
		for (i = 0; i < str.length; i++) {
			c = str.charCodeAt(i);
			if (c < 0x80) {
				out[j++] = c;
			} else if (c < 0x800) {
				out[j++] = 0xC0 | c >> 6;
				out[j++] = 0x80 | c & 0x3F;
			} else if (c >= 0xD800 && c <= 0xDBFF) {
				var cp = 0x10000 + ((c - 0xD800) << 10) + (str.charCodeAt(++i) - 0xDC00);
				out[j++] = 0xF0 | cp >> 18;
				out[j++] = 0x80 | cp >> 12 & 0x3F;
				out[j++] = 0x80 | cp >> 6 & 0x3F;
				out[j++] = 0x80 | cp & 0x3F;
			} else {
				out[j++] = 0xE0 | c >> 12;
				out[j++] = 0x80 | c >> 6 & 0x3F;
				out[j++] = 0x80 | c & 0x3F;
			}
		}
		return out;
	}

	var encoders = new WeakMap();

	function TextEncoder() {
		web.requireNew(new.target, "TextEncoder");
		encoders.set(this, true);
	}
	web.iface(TextEncoder, "TextEncoder", 0);
	web.members(TextEncoder.prototype, {
		get encoding() {
			web.brand(encoders, this, "TextEncoder");
			return "utf-8";
		},
		encode(input = "") {
			web.brand(encoders, this, "TextEncoder");
			return utf8Encode(web.toUSVString(input));
		},
		encodeInto(source, destination) {
			web.brand(encoders, this, "TextEncoder");
			web.requireArgs(2, arguments.length, "Failed to execute 'encodeInto' on 'TextEncoder'");
			var s = web.toUSVString(source);
			if (!(destination instanceof Uint8Array)) {
				throw new TypeError("Failed to execute 'encodeInto' on 'TextEncoder': parameter 2 is not of type 'Uint8Array'");
			}
			var read = 0, written = 0, room = destination.length;
			for (var i = 0; i < s.length; i++) {
				var c = s.charCodeAt(i), cp = c, k;
				if (c >= 0xD800 && c <= 0xDBFF) cp = 0x10000 + ((c - 0xD800) << 10) + (s.charCodeAt(i + 1) - 0xDC00);
				k = cp < 0x80 ? 1 : cp < 0x800 ? 2 : cp < 0x10000 ? 3 : 4;
				if (room - written < k) break;
				if (k === 1) {
					destination[written] = cp;
				} else if (k === 2) {
					destination[written] = 0xC0 | cp >> 6;
					destination[written + 1] = 0x80 | cp & 0x3F;
				} else if (k === 3) {
					destination[written] = 0xE0 | cp >> 12;
					destination[written + 1] = 0x80 | cp >> 6 & 0x3F;
					destination[written + 2] = 0x80 | cp & 0x3F;
				} else {
					destination[written] = 0xF0 | cp >> 18;
					destination[written + 1] = 0x80 | cp >> 12 & 0x3F;
					destination[written + 2] = 0x80 | cp >> 6 & 0x3F;
					destination[written + 3] = 0x80 | cp & 0x3F;
					i++;
					read++;
				}
				written += k;
				read++;
			}
			return { read: read, written: written };
		}
	});
	web.expose("TextEncoder", TextEncoder);

	// --- decoding (in Go) ---

	var scratch = new SharedArrayBuffer(64 * 1024);

	function scratchFor(n) {
		if (scratch.byteLength < n) scratch = new SharedArrayBuffer(Math.max(n, 2 * scratch.byteLength));
		return scratch;
	}

	// newDecoder is the decoder half of TextDecoderCommon: the encoding, the
	// error mode, ignore BOM, BOM seen, and the decoder's state and queued
	// bytes (only a fatal error leaves any).
	function newDecoder(name, fatal, ignoreBOM) {
		var state = new SharedArrayBuffer(32);
		return {
			name: name, fatal: fatal, ignoreBOM: ignoreBOM, bomSeen: false,
			state: state, words: new Int32Array(state), queued: null, doNotFlush: false
		};
	}

	function resetDecoder(d) {
		d.words.fill(0);
		d.queued = null;
		d.bomSeen = false;
	}

	// checkBufferSource is the AllowSharedBufferSource conversion: anything but
	// an ArrayBuffer, a SharedArrayBuffer or a view of one is a TypeError.
	function checkBufferSource(v, what) {
		if (!(v instanceof ArrayBuffer || v instanceof SharedArrayBuffer || ArrayBuffer.isView(v))) {
			throw new TypeError(what + " is not of type '(ArrayBuffer or ArrayBufferView)'");
		}
		return v;
	}

	// bufferSourceBytes views a buffer source's bytes, at the moment the
	// standard copies them; a detached buffer holds none.
	function bufferSourceBytes(v) {
		try {
			if (ArrayBuffer.isView(v)) return new Uint8Array(v.buffer, v.byteOffset, v.byteLength);
			return new Uint8Array(v);
		} catch (e) {
			return new Uint8Array(0); // detached
		}
	}

	// runDecoder decodes the queued bytes then bytes, through end-of-queue when
	// flush, and serializes the output (dropping a leading BOM for the UTF-8
	// and UTF-16 encodings unless ignore BOM).
	function runDecoder(d, bytes, flush) {
		var n = (d.queued ? d.queued.length : 0) + (bytes ? bytes.length : 0);
		var buf = scratchFor(n);
		var view = new Uint8Array(buf, 0, n);
		if (d.queued) view.set(d.queued);
		if (bytes) view.set(bytes, d.queued ? d.queued.length : 0);
		d.queued = null;
		var out;
		try {
			out = textDecode(d.name, buf, n, d.state, flush, d.fatal);
		} catch (e) {
			var left = d.words[6];
			if (left > 0) d.queued = new Uint8Array(buf.slice(0, left));
			throw e;
		}
		if (!d.ignoreBOM && !d.bomSeen && out.length > 0 &&
			(d.name === "utf-8" || d.name === "utf-16le" || d.name === "utf-16be")) {
			d.bomSeen = true;
			if (out.charCodeAt(0) === 0xFEFF) out = out.slice(1);
		}
		return out;
	}

	function getEncoding(label, iface) {
		var name = encodingName(label);
		if (name === null || name === "replacement") {
			throw new RangeError("Failed to construct '" + iface + "': The encoding label provided ('" + label + "') is invalid.");
		}
		return name;
	}

	function decoderOptions(options, what) {
		var o = web.toDictionary(options, what);
		return { fatal: !!o.fatal, ignoreBOM: !!o.ignoreBOM };
	}

	var decoders = new WeakMap();

	function TextDecoder(label = "utf-8", options = undefined) {
		web.requireNew(new.target, "TextDecoder");
		label = web.toDOMString(label);
		var o = decoderOptions(options, "TextDecoderOptions");
		decoders.set(this, newDecoder(getEncoding(label, "TextDecoder"), o.fatal, o.ignoreBOM));
	}
	web.iface(TextDecoder, "TextDecoder", 0);
	web.members(TextDecoder.prototype, {
		get encoding() { return web.brand(decoders, this, "TextDecoder").name; },
		get fatal() { return web.brand(decoders, this, "TextDecoder").fatal; },
		get ignoreBOM() { return web.brand(decoders, this, "TextDecoder").ignoreBOM; },
		decode(input = undefined, options = undefined) {
			var d = web.brand(decoders, this, "TextDecoder");
			if (input !== undefined) checkBufferSource(input, "Failed to execute 'decode' on 'TextDecoder': parameter 1");
			var stream = !!web.toDictionary(options, "TextDecodeOptions").stream;
			if (!d.doNotFlush) resetDecoder(d);
			d.doNotFlush = stream;
			return runDecoder(d, input === undefined ? null : bufferSourceBytes(input), !stream);
		}
	});
	web.expose("TextDecoder", TextDecoder);

	// utf8Decode is the standard's "UTF-8 decode" (a leading BOM dropped, errors
	// replaced), for Response.text() and json().
	web.utf8Decode = function (bytes) {
		return runDecoder(newDecoder("utf-8", false, false), bytes, true);
	};

	// utf8DecodeWithoutBOM is "UTF-8 decode without BOM": a BOM stays.
	web.utf8DecodeWithoutBOM = function (bytes) {
		return runDecoder(newDecoder("utf-8", false, true), bytes, true);
	};

	// utf8Encode is "UTF-8 encode" of a scalar value string.
	web.utf8Encode = utf8Encode;

	// --- the streams ---

	var transforms = new WeakMap();

	function genericTransform(proto, iface) {
		web.members(proto, {
			get readable() { return web.brand(transforms, this, iface).transform.readable; },
			get writable() { return web.brand(transforms, this, iface).transform.writable; }
		});
	}

	function TextDecoderStream(label = "utf-8", options = undefined) {
		web.requireNew(new.target, "TextDecoderStream");
		label = web.toDOMString(label);
		var o = decoderOptions(options, "TextDecoderOptions");
		var d = newDecoder(getEncoding(label, "TextDecoderStream"), o.fatal, o.ignoreBOM);
		var transform = new TransformStream(web.dict({
			transform: function (chunk, controller) {
				var out = runDecoder(d, bufferSourceBytes(checkBufferSource(chunk, "TextDecoderStream chunk")), false);
				if (out !== "") controller.enqueue(out);
			},
			flush: function (controller) {
				var out = runDecoder(d, null, true);
				if (out !== "") controller.enqueue(out);
			}
		}), web.dict({}), web.dict({}));
		transforms.set(this, { decoder: d, transform: transform });
	}
	web.iface(TextDecoderStream, "TextDecoderStream", 0);
	web.members(TextDecoderStream.prototype, {
		get encoding() { return web.brand(transforms, this, "TextDecoderStream").decoder.name; },
		get fatal() { return web.brand(transforms, this, "TextDecoderStream").decoder.fatal; },
		get ignoreBOM() { return web.brand(transforms, this, "TextDecoderStream").decoder.ignoreBOM; }
	});
	genericTransform(TextDecoderStream.prototype, "TextDecoderStream");
	web.expose("TextDecoderStream", TextDecoderStream);

	function TextEncoderStream() {
		web.requireNew(new.target, "TextEncoderStream");
		var leading = ""; // a leading surrogate split from its trailing one
		var transform = new TransformStream(web.dict({
			transform: function (chunk, controller) {
				var s = leading + web.toDOMString(chunk);
				leading = "";
				var last = s.charCodeAt(s.length - 1);
				if (last >= 0xD800 && last <= 0xDBFF) {
					leading = s.slice(-1);
					s = s.slice(0, -1);
				}
				var bytes = utf8Encode(web.toUSVString(s));
				if (bytes.length > 0) controller.enqueue(bytes);
			},
			flush: function (controller) {
				if (leading !== "") controller.enqueue(new Uint8Array([0xEF, 0xBF, 0xBD]));
			}
		}), web.dict({}), web.dict({}));
		transforms.set(this, { transform: transform });
	}
	web.iface(TextEncoderStream, "TextEncoderStream", 0);
	web.members(TextEncoderStream.prototype, {
		get encoding() {
			web.brand(transforms, this, "TextEncoderStream");
			return "utf-8";
		}
	});
	genericTransform(TextEncoderStream.prototype, "TextEncoderStream");
	web.expose("TextEncoderStream", TextEncoderStream);
})();
