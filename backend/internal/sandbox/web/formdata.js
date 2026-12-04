// FormData (XHR Standard), with the multipart/form-data encoding (HTML) and
// the parsers the body mixin's formData() uses (Fetch), for the sandbox's web
// platform layer. Runs after file.js.
(function () {
	"use strict";

	var G = globalThis;
	var web = G.__arclamp_web;

	var forms = new WeakMap(); // FormData → its entry list, [name, value] pairs

	function FormData(form = undefined, submitter = null) {
		web.requireNew(new.target, "FormData");
		// There are no form elements here, so nothing converts to one.
		if (form !== undefined) {
			throw new TypeError("Failed to construct 'FormData': parameter 1 is not of type 'HTMLFormElement'");
		}
		if (submitter !== undefined && submitter !== null) {
			throw new TypeError("Failed to construct 'FormData': parameter 2 is not of type 'HTMLElement'");
		}
		forms.set(this, []);
	}
	web.iface(FormData, "FormData", 0);

	// createEntry is XHR's "create an entry": a Blob becomes a File named
	// "blob", and a filename renames a File (keeping its lastModified).
	function createEntry(name, value, filename) {
		if (web.isBlob(value)) {
			if (!web.isFile(value)) {
				value = web.makeFile(web.blobBytes(value), filename === undefined ? "blob" : filename, web.blobType(value));
			} else if (filename !== undefined) {
				value = web.makeFile(web.blobBytes(value), filename, web.blobType(value), web.fileLastModified(value));
			}
		}
		return [name, value];
	}

	// entryArgs resolves append()'s and set()'s overloads, (name, value) and
	// (name, blobValue, filename), and converts their arguments.
	function entryArgs(op, argc, name, value, filename) {
		web.requireArgs(2, argc, "Failed to execute '" + op + "' on 'FormData'");
		name = web.toUSVString(name);
		if (argc >= 3 || web.isBlob(value)) {
			if (!web.isBlob(value)) {
				throw new TypeError("Failed to execute '" + op + "' on 'FormData': parameter 2 is not of type 'Blob'");
			}
			return createEntry(name, value, filename === undefined ? undefined : web.toUSVString(filename));
		}
		return createEntry(name, web.toUSVString(value));
	}

	web.members(FormData.prototype, {
		append(name, value, filename = undefined) {
			var list = web.brand(forms, this, "FormData");
			list.push(entryArgs("append", arguments.length, name, value, filename));
		},
		delete(name) {
			var list = web.brand(forms, this, "FormData");
			web.requireArgs(1, arguments.length, "Failed to execute 'delete' on 'FormData'");
			name = web.toUSVString(name);
			for (var i = list.length - 1; i >= 0; i--) {
				if (list[i][0] === name) list.splice(i, 1);
			}
		},
		get(name) {
			var list = web.brand(forms, this, "FormData");
			web.requireArgs(1, arguments.length, "Failed to execute 'get' on 'FormData'");
			name = web.toUSVString(name);
			for (var i = 0; i < list.length; i++) {
				if (list[i][0] === name) return list[i][1];
			}
			return null;
		},
		getAll(name) {
			var list = web.brand(forms, this, "FormData");
			web.requireArgs(1, arguments.length, "Failed to execute 'getAll' on 'FormData'");
			name = web.toUSVString(name);
			return list.filter(function (e) { return e[0] === name; }).map(function (e) { return e[1]; });
		},
		has(name) {
			var list = web.brand(forms, this, "FormData");
			web.requireArgs(1, arguments.length, "Failed to execute 'has' on 'FormData'");
			name = web.toUSVString(name);
			return list.some(function (e) { return e[0] === name; });
		},
		set(name, value, filename = undefined) {
			var list = web.brand(forms, this, "FormData");
			var entry = entryArgs("set", arguments.length, name, value, filename);
			var first = -1;
			for (var i = list.length - 1; i >= 0; i--) {
				if (list[i][0] !== entry[0]) continue;
				if (first >= 0) list.splice(first, 1);
				first = i;
			}
			if (first >= 0) list[first] = entry;
			else list.push(entry);
		}
	});
	web.pairIterable(FormData, "FormData", forms, function (fd) { return forms.get(fd); });
	web.expose("FormData", FormData);

	web.isFormData = function (v) { return forms.has(v); };
	web.formDataEntries = function (fd) { return forms.get(fd); };

	// makeFormData is a new FormData whose entry list is entries.
	web.makeFormData = function (entries) {
		var fd = Object.create(FormData.prototype);
		forms.set(fd, entries);
		return fd;
	};

	// --- multipart/form-data ---

	var CRLF = [13, 10];

	function normalizeNewlines(s) {
		return s.replace(/\r\n|\r|\n/g, "\r\n");
	}

	// escapeName is the escaping of field names and filenames: LF, CR and "
	// percent-encoded, nothing else.
	function escapeName(s) {
		return s.replace(/[\n\r"]/g, function (c) {
			return c === "\n" ? "%0A" : c === "\r" ? "%0D" : "%22";
		});
	}

	function newBoundary() {
		var s = "----formdata-arclamp-";
		for (var i = 0; i < 24; i++) s += "0123456789abcdefghijklmnopqrstuvwxyz"[Math.floor(Math.random() * 36)];
		return s;
	}

	// multipartEncode is the multipart/form-data encoding algorithm with
	// UTF-8: the body's bytes, and the boundary string its type names.
	web.multipartEncode = function (entries) {
		var boundary = newBoundary();
		var parts = [], total = 0;
		function push(bytes) {
			parts.push(bytes);
			total += bytes.length;
		}
		function text(s) { push(web.utf8Encode(s)); }
		entries.forEach(function (e) {
			var name = escapeName(normalizeNewlines(e[0]));
			text("--" + boundary + "\r\nContent-Disposition: form-data; name=\"" + name + "\"");
			if (web.isFile(e[1])) {
				var type = web.blobType(e[1]) || "application/octet-stream";
				text("; filename=\"" + escapeName(web.fileName(e[1])) + "\"\r\nContent-Type: " + type + "\r\n\r\n");
				push(web.blobBytes(e[1]));
				push(new Uint8Array(CRLF));
			} else {
				text("\r\n\r\n" + normalizeNewlines(e[1]) + "\r\n");
			}
		});
		text("--" + boundary + "--\r\n");
		var out = new Uint8Array(total), off = 0;
		parts.forEach(function (p) {
			out.set(p, off);
			off += p.length;
		});
		return { bytes: out, boundary: boundary };
	};

	function indexOf(bytes, pattern, from) {
		outer: for (var i = from; i + pattern.length <= bytes.length; i++) {
			for (var j = 0; j < pattern.length; j++) {
				if (bytes[i + j] !== pattern[j]) continue outer;
			}
			return i;
		}
		return -1;
	}

	function latin1(bytes, start, end) {
		var s = "";
		for (var i = start; i < end; i++) s += String.fromCharCode(bytes[i]);
		return s;
	}

	function asciiBytes(s) {
		var out = new Uint8Array(s.length);
		for (var i = 0; i < s.length; i++) out[i] = s.charCodeAt(i);
		return out;
	}

	// dispositionParams parses a part's Content-Disposition value: form-data,
	// then ;-separated name=value parameters, quoted or not. Names are
	// case-insensitive; a quoted value ends at the next ", since the encoder
	// percent-escapes any in it. Values stay bytes (as a Latin-1 string) for the
	// caller to UTF-8 decode.
	function dispositionParams(value) {
		var m = /^[\t ]*form-data[\t ]*(;|$)/i.exec(value);
		if (!m) return null;
		var params = Object.create(null);
		var re = /;?[\t ]*([^=;\t ]+)[\t ]*=[\t ]*(?:"([^"]*)"|([^;\t ]*))[\t ]*/g;
		var rest = value.slice(m[0].length - (m[1] === ";" ? 1 : 0));
		var p;
		while ((p = re.exec(rest)) !== null && p[0] !== "") {
			var key = p[1].toLowerCase();
			if (!(key in params)) params[key] = p[2] !== undefined ? p[2] : p[3];
		}
		return params;
	}

	function multipartFail() {
		throw new TypeError("the body isn't valid multipart/form-data");
	}

	// multipartParse parses bytes as multipart/form-data (RFC 7578) with
	// boundary, into an entry list, or throws a TypeError.
	web.multipartParse = function (bytes, boundary) {
		if (typeof boundary !== "string" || boundary === "" || /[^\x00-\xFF]/.test(boundary)) multipartFail();
		var delim = asciiBytes("--" + boundary);
		var entries = [];
		// The body starts with the first delimiter (a preamble before it is
		// ignored), and every delimiter after it is on a line of its own.
		var pos = indexOf(bytes, delim, 0);
		if (pos < 0 || (pos > 0 && indexOf(bytes, asciiBytes("\r\n--" + boundary), pos - 2) !== pos - 2)) multipartFail();
		var next = asciiBytes("\r\n--" + boundary);
		pos += delim.length;
		for (;;) {
			// After a delimiter: "--" closes the body; else optional whitespace
			// and CRLF start a part.
			if (bytes[pos] === 45 && bytes[pos + 1] === 45) return entries;
			while (bytes[pos] === 32 || bytes[pos] === 9) pos++;
			if (bytes[pos] !== 13 || bytes[pos + 1] !== 10) multipartFail();
			pos += 2;
			var headersEnd = indexOf(bytes, [13, 10, 13, 10], pos - 2);
			if (headersEnd < 0) multipartFail();
			var name = null, filename, type = null;
			var lines = headersEnd === pos - 2 ? [] : latin1(bytes, pos, headersEnd).split("\r\n");
			lines.forEach(function (line) {
				var colon = line.indexOf(":");
				if (colon <= 0) multipartFail();
				var hname = line.slice(0, colon).toLowerCase();
				var hvalue = line.slice(colon + 1).replace(/^[\t ]+|[\t ]+$/g, "");
				if (hname === "content-disposition") {
					var params = dispositionParams(hvalue);
					if (params === null || params.name === undefined) multipartFail();
					name = params.name;
					filename = params.filename;
				} else if (hname === "content-type") {
					type = hvalue;
				}
			});
			if (name === null) multipartFail();
			var start = headersEnd + 4;
			var end = indexOf(bytes, next, start);
			if (end < 0) multipartFail();
			var content = bytes.slice(start, end);
			name = web.utf8DecodeWithoutBOM(asciiBytes(name));
			if (filename !== undefined) {
				var file = web.makeFile(content, web.utf8DecodeWithoutBOM(asciiBytes(filename)), type === null ? "text/plain" : type);
				entries.push([name, file]);
			} else {
				entries.push([name, web.utf8DecodeWithoutBOM(content)]);
			}
			pos = end + next.length;
		}
	};

	// urlencodedParse is the application/x-www-form-urlencoded parser (URL
	// Standard), over bytes.
	web.urlencodedParse = function (bytes) {
		var entries = [];
		var start = 0;
		for (var i = 0; i <= bytes.length; i++) {
			if (i < bytes.length && bytes[i] !== 38) continue; // &
			if (i > start) {
				var seq = bytes.subarray(start, i);
				var eq = seq.indexOf(61); // =
				var n = eq < 0 ? seq : seq.subarray(0, eq);
				var v = eq < 0 ? new Uint8Array(0) : seq.subarray(eq + 1);
				entries.push([web.utf8DecodeWithoutBOM(percentDecode(n)), web.utf8DecodeWithoutBOM(percentDecode(v))]);
			}
			start = i + 1;
		}
		return entries;
	};

	function hexValue(b) {
		if (b >= 48 && b <= 57) return b - 48;
		if (b >= 65 && b <= 70) return b - 55;
		if (b >= 97 && b <= 102) return b - 87;
		return -1;
	}

	// percentDecode is the URL Standard's percent-decode, with 0x2B (+) as
	// 0x20 (space) first.
	function percentDecode(bytes) {
		var out = new Uint8Array(bytes.length), n = 0;
		for (var i = 0; i < bytes.length; i++) {
			var b = bytes[i];
			if (b === 43) {
				out[n++] = 32;
			} else if (b === 37 && i + 2 < bytes.length && hexValue(bytes[i + 1]) >= 0 && hexValue(bytes[i + 2]) >= 0) {
				out[n++] = hexValue(bytes[i + 1]) * 16 + hexValue(bytes[i + 2]);
				i += 2;
			} else {
				out[n++] = b;
			}
		}
		return out.subarray(0, n);
	}
})();
