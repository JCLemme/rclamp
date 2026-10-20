// Corrections to the vendored Streams polyfill (streams.js) where it lags the
// Streams Standard, applied after it loads rather than by editing it.
(function () {
	"use strict";

	var G = globalThis;
	var web = G.__arclamp_web;
	var ReadableStream = G.ReadableStream;

	// A stream's async iterator inherits from %AsyncIteratorPrototype% (the
	// WebIDL async iterable binding); the polyfill's builds on Object.prototype.
	var asyncIteratorPrototype = Object.getPrototypeOf(Object.getPrototypeOf(async function* () {}).prototype);
	var iteratorPrototype = Object.getPrototypeOf(new ReadableStream().values());
	if (Object.getPrototypeOf(iteratorPrototype) !== asyncIteratorPrototype) {
		Object.setPrototypeOf(iteratorPrototype, asyncIteratorPrototype);
	}

	// ReadableStream.from takes an async_iterable<any>, which only an object
	// converts to: a string is iterable but is a TypeError here.
	var from = ReadableStream.from;
	web.members(ReadableStream, {
		from(asyncIterable) {
			if (asyncIterable === null || (typeof asyncIterable !== "object" && typeof asyncIterable !== "function")) {
				throw new TypeError("ReadableStream.from: the argument is not an async iterable object");
			}
			return from.call(this, asyncIterable);
		}
	});
})();
