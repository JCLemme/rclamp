// arclamp prelude — injected (prepended) into every sandbox script (§5.6).
// It wires the console helpers and a Response-shaped fetch() around the
// low-level Go bridges, and stays the seam where a future library loader
// (arclamp.require) plugs in.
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

// fetch: wraps the Go bridge into a Response-like object.
function fetch(url, opts) {
	opts = opts || {};
	var headers = typeof opts.headers === "string" ? opts.headers : JSON.stringify(opts.headers || {});
	return __arclamp_fetch(url, { method: opts.method || "GET", headers: headers, body: opts.body || "" }).then(function (r) {
		return {
			ok: r.ok,
			status: r.status,
			text: function () { return r.body; },
			json: function () { return JSON.parse(r.body); }
		};
	});
}