// DOMException (WebIDL), Event and EventTarget (DOM), and AbortController and
// AbortSignal (DOM), for the sandbox's web platform layer. The first file the
// sandbox runs (web.go); the others build on what it leaves in
// __arclamp_web.
//
// Interfaces follow the WebIDL ECMAScript binding: interface objects are
// writable, configurable, non-enumerable globals with the constructor's
// required-argument count as length; attributes are enumerable, configurable
// accessors and operations enumerable, writable functions (neither
// constructible) on the prototype, all brand-checked; constants sit on both
// the interface object and its prototype. Operations are written as concise
// methods, and optional arguments with defaults, so that their length and
// non-constructibility come out the way WebIDL has them.
(function () {
	"use strict";

	var G = globalThis;
	var web = {};
	Object.defineProperty(G, "__arclamp_web", { value: web });

	var log = G.__arclamp_log;
	var setTimeoutFn = G.setTimeout;
	var timeOrigin = Date.now();

	// --- WebIDL helpers ---

	web.toDOMString = function (v) {
		if (typeof v === "symbol") throw new TypeError("Cannot convert a Symbol value to a string");
		return String(v);
	};

	// toUSVString: a DOMString with lone surrogates replaced by U+FFFD.
	web.toUSVString = function (v) {
		var s = web.toDOMString(v);
		return typeof s.toWellFormed === "function" ? s.toWellFormed() : s.replace(/[\uD800-\uDBFF](?![\uDC00-\uDFFF])|(^|[^\uD800-\uDBFF])[\uDC00-\uDFFF]/g, function (m, p) {
			return (p === undefined ? "" : p) + "\uFFFD";
		});
	};

	// toDictionary: undefined and null are an empty dictionary; anything else
	// that isn't an object is a TypeError.
	web.toDictionary = function (v, what) {
		if (v === undefined || v === null) return {};
		if (typeof v !== "object" && typeof v !== "function") {
			throw new TypeError(what + " can't be converted to a dictionary");
		}
		return v;
	};

	web.expose = function (name, value) {
		Object.defineProperty(G, name, { value: value, writable: true, enumerable: false, configurable: true });
	};

	// iface finishes an interface object: name, length, a non-writable
	// prototype carrying the class string.
	web.iface = function (C, name, length) {
		Object.defineProperty(C, "name", { value: name });
		Object.defineProperty(C, "length", { value: length });
		Object.defineProperty(C, "prototype", { writable: false });
		Object.defineProperty(C.prototype, Symbol.toStringTag, { value: name, configurable: true });
	};

	// members installs an object literal's concise methods and accessors with
	// WebIDL's attributes.
	web.members = function (target, literal) {
		Object.getOwnPropertyNames(literal).concat(Object.getOwnPropertySymbols(literal)).forEach(function (k) {
			var d = Object.getOwnPropertyDescriptor(literal, k);
			d.enumerable = typeof k !== "symbol";
			d.configurable = true;
			if ("value" in d) d.writable = true;
			Object.defineProperty(target, k, d);
		});
	};

	web.constants = function (C, table) {
		Object.keys(table).forEach(function (k) {
			var d = { value: table[k], writable: false, enumerable: true, configurable: false };
			Object.defineProperty(C, k, d);
			Object.defineProperty(C.prototype, k, d);
		});
	};

	// brand returns obj's internal slots in map, or throws as an illegal
	// invocation on anything else.
	web.brand = function (map, obj, iface) {
		var s = map.get(obj);
		if (s === undefined) throw new TypeError("Illegal invocation: not a " + iface);
		return s;
	};

	// pairIterable gives an interface WebIDL's iterable<K, V> (pair iterator)
	// members: entries, keys, values, forEach and @@iterator, over pairs(obj),
	// called afresh at every step so the iteration sees changes made during it.
	var IteratorPrototype = Object.getPrototypeOf(Object.getPrototypeOf([][Symbol.iterator]()));
	web.pairIterable = function (C, iface, slots, pairs) {
		var iterators = new WeakMap();
		var iteratorPrototype = Object.create(IteratorPrototype);
		web.members(iteratorPrototype, {
			next() {
				var it = web.brand(iterators, this, iface + " Iterator");
				var list = pairs(it.target);
				if (it.index >= list.length) return { value: undefined, done: true };
				var pair = list[it.index++];
				var value = it.kind === "key" ? pair[0] : it.kind === "value" ? pair[1] : [pair[0], pair[1]];
				return { value: value, done: false };
			}
		});
		Object.defineProperty(iteratorPrototype, Symbol.toStringTag, { value: iface + " Iterator", configurable: true });
		function iterator(target, kind) {
			var it = Object.create(iteratorPrototype);
			iterators.set(it, { target: target, kind: kind, index: 0 });
			return it;
		}
		web.members(C.prototype, {
			entries() {
				web.brand(slots, this, iface);
				return iterator(this, "key+value");
			},
			keys() {
				web.brand(slots, this, iface);
				return iterator(this, "key");
			},
			values() {
				web.brand(slots, this, iface);
				return iterator(this, "value");
			},
			forEach(callback, thisArg = undefined) {
				web.brand(slots, this, iface);
				if (typeof callback !== "function") {
					throw new TypeError("Failed to execute 'forEach' on '" + iface + "': parameter 1 is not of type 'Function'");
				}
				var list = pairs(this);
				for (var i = 0; i < list.length; i++) {
					callback.call(thisArg, list[i][1], list[i][0], this);
					list = pairs(this);
				}
			}
		});
		Object.defineProperty(C.prototype, Symbol.iterator, {
			value: C.prototype.entries, writable: true, enumerable: false, configurable: true
		});
	};

	// toByteString is WebIDL's ByteString: a string of code units no higher
	// than 0xFF.
	web.toByteString = function (v) {
		var s = web.toDOMString(v);
		for (var i = 0; i < s.length; i++) {
			if (s.charCodeAt(i) > 0xFF) throw new TypeError("Cannot convert a string with characters above U+00FF to a ByteString");
		}
		return s;
	};

	// toSequence is WebIDL's sequence<T> conversion: an iterable object, its
	// items converted by each in order.
	web.toSequence = function (v, what, each) {
		if (v === null || (typeof v !== "object" && typeof v !== "function")) {
			throw new TypeError(what + " can't be converted to a sequence");
		}
		var method = v[Symbol.iterator];
		if (typeof method !== "function") throw new TypeError(what + " is not iterable");
		var out = [];
		for (var it = method.call(v), step; !(step = it.next()).done;) out.push(each ? each(step.value) : step.value);
		return out;
	};

	// dict is a dictionary the platform passes to a constructor: it has no
	// prototype, so nothing a script adds to Object.prototype reads as one of
	// its members.
	web.dict = function (members) {
		return Object.assign(Object.create(null), members);
	};

	web.requireNew = function (target, iface) {
		if (target === undefined) {
			throw new TypeError("Failed to construct '" + iface + "': Please use the 'new' operator");
		}
	};

	web.requireArgs = function (n, have, what) {
		if (have < n) {
			throw new TypeError(what + ": " + n + " argument" + (n > 1 ? "s" : "") + " required, but only " + have + " present");
		}
	};

	// reportError is "report the exception" for exceptions from listeners and
	// other callbacks the platform invokes: logged, never rethrown.
	web.reportError = function (err) {
		var msg;
		try {
			msg = err && err.stack ? String(err.stack) : String(err);
		} catch (e) {
			msg = "(unprintable exception)";
		}
		log("[error] Uncaught " + msg);
	};

	// --- DOMException ---

	var legacyCodes = {
		IndexSizeError: 1, HierarchyRequestError: 3, WrongDocumentError: 4, InvalidCharacterError: 5,
		NoModificationAllowedError: 7, NotFoundError: 8, NotSupportedError: 9, InUseAttributeError: 10,
		InvalidStateError: 11, SyntaxError: 12, InvalidModificationError: 13, NamespaceError: 14,
		InvalidAccessError: 15, TypeMismatchError: 17, SecurityError: 18, NetworkError: 19,
		AbortError: 20, URLMismatchError: 21, QuotaExceededError: 22, TimeoutError: 23,
		InvalidNodeTypeError: 24, DataCloneError: 25
	};
	var exceptions = new WeakMap();

	function DOMException(message = undefined, name = undefined) {
		web.requireNew(new.target, "DOMException");
		// A real Error object (its [[ErrorData]] and stack), with name and
		// message held as slots behind the prototype's getters.
		var e = Reflect.construct(Error, [], new.target);
		exceptions.set(e, {
			message: message === undefined ? "" : web.toDOMString(message),
			name: name === undefined ? "Error" : web.toDOMString(name)
		});
		return e;
	}
	DOMException.prototype = Object.create(Error.prototype, {
		constructor: { value: DOMException, writable: true, configurable: true }
	});
	web.iface(DOMException, "DOMException", 0);
	web.members(DOMException.prototype, {
		get name() { return web.brand(exceptions, this, "DOMException").name; },
		get message() { return web.brand(exceptions, this, "DOMException").message; },
		get code() { return legacyCodes[web.brand(exceptions, this, "DOMException").name] || 0; }
	});
	web.constants(DOMException, {
		INDEX_SIZE_ERR: 1, DOMSTRING_SIZE_ERR: 2, HIERARCHY_REQUEST_ERR: 3, WRONG_DOCUMENT_ERR: 4,
		INVALID_CHARACTER_ERR: 5, NO_DATA_ALLOWED_ERR: 6, NO_MODIFICATION_ALLOWED_ERR: 7, NOT_FOUND_ERR: 8,
		NOT_SUPPORTED_ERR: 9, INUSE_ATTRIBUTE_ERR: 10, INVALID_STATE_ERR: 11, SYNTAX_ERR: 12,
		INVALID_MODIFICATION_ERR: 13, NAMESPACE_ERR: 14, INVALID_ACCESS_ERR: 15, VALIDATION_ERR: 16,
		TYPE_MISMATCH_ERR: 17, SECURITY_ERR: 18, NETWORK_ERR: 19, ABORT_ERR: 20, URL_MISMATCH_ERR: 21,
		QUOTA_EXCEEDED_ERR: 22, TIMEOUT_ERR: 23, INVALID_NODE_TYPE_ERR: 24, DATA_CLONE_ERR: 25
	});
	web.expose("DOMException", DOMException);
	web.DOMException = DOMException;

	// --- Event ---

	var NONE = 0, AT_TARGET = 2;
	var events = new WeakMap();
	var trustedEvent = {}; // passed as the 3rd constructor argument by the platform only

	function eventInit(dict) {
		var d = web.toDictionary(dict, "EventInit");
		return { bubbles: !!d.bubbles, cancelable: !!d.cancelable, composed: !!d.composed };
	}

	// The isTrusted getter is [LegacyUnforgeable]: an own property of every
	// event, the same getter for all of them.
	var isTrustedGetter = Object.getOwnPropertyDescriptor({
		get isTrusted() { return web.brand(events, this, "Event").trusted; }
	}, "isTrusted").get;

	function Event(type, eventInitDict = undefined) {
		web.requireNew(new.target, "Event");
		web.requireArgs(1, arguments.length, "Failed to construct 'Event'");
		var init = eventInit(eventInitDict);
		events.set(this, {
			type: web.toDOMString(type), target: null, currentTarget: null, eventPhase: NONE,
			bubbles: init.bubbles, cancelable: init.cancelable, composed: init.composed,
			canceled: false, stopPropagation: false, stopImmediate: false, inPassiveListener: false,
			dispatching: false, initialized: true, trusted: arguments[2] === trustedEvent,
			timeStamp: Date.now() - timeOrigin
		});
		Object.defineProperty(this, "isTrusted", { get: isTrustedGetter, enumerable: true, configurable: false });
	}
	web.iface(Event, "Event", 1);
	web.members(Event.prototype, {
		get type() { return web.brand(events, this, "Event").type; },
		get target() { return web.brand(events, this, "Event").target; },
		get srcElement() { return web.brand(events, this, "Event").target; },
		get currentTarget() { return web.brand(events, this, "Event").currentTarget; },
		composedPath() {
			var e = web.brand(events, this, "Event");
			return e.currentTarget === null ? [] : [e.currentTarget];
		},
		get eventPhase() { return web.brand(events, this, "Event").eventPhase; },
		stopPropagation() { web.brand(events, this, "Event").stopPropagation = true; },
		get cancelBubble() { return web.brand(events, this, "Event").stopPropagation; },
		set cancelBubble(v) { if (v) web.brand(events, this, "Event").stopPropagation = true; },
		stopImmediatePropagation() {
			var e = web.brand(events, this, "Event");
			e.stopPropagation = e.stopImmediate = true;
		},
		get bubbles() { return web.brand(events, this, "Event").bubbles; },
		get cancelable() { return web.brand(events, this, "Event").cancelable; },
		get returnValue() { return !web.brand(events, this, "Event").canceled; },
		set returnValue(v) { if (!v) setCanceled(web.brand(events, this, "Event")); },
		preventDefault() { setCanceled(web.brand(events, this, "Event")); },
		get defaultPrevented() { return web.brand(events, this, "Event").canceled; },
		get composed() { return web.brand(events, this, "Event").composed; },
		get timeStamp() { return web.brand(events, this, "Event").timeStamp; },
		initEvent(type, bubbles = false, cancelable = false) {
			var e = web.brand(events, this, "Event");
			web.requireArgs(1, arguments.length, "Failed to execute 'initEvent' on 'Event'");
			if (e.dispatching) return;
			e.initialized = true;
			e.stopPropagation = e.stopImmediate = e.canceled = false;
			e.trusted = false;
			e.target = null;
			e.type = web.toDOMString(type);
			e.bubbles = !!bubbles;
			e.cancelable = !!cancelable;
		}
	});
	web.constants(Event, { NONE: 0, CAPTURING_PHASE: 1, AT_TARGET: 2, BUBBLING_PHASE: 3 });

	function setCanceled(e) {
		if (e.cancelable && !e.inPassiveListener) e.canceled = true;
	}

	web.expose("Event", Event);

	// --- CustomEvent ---

	var details = new WeakMap();

	function CustomEvent(type, eventInitDict = undefined) {
		web.requireNew(new.target, "CustomEvent");
		web.requireArgs(1, arguments.length, "Failed to construct 'CustomEvent'");
		var dict = web.toDictionary(eventInitDict, "CustomEventInit");
		var e = Reflect.construct(Event, [type, dict], new.target);
		details.set(e, dict.detail === undefined ? null : dict.detail);
		return e;
	}
	CustomEvent.prototype = Object.create(Event.prototype, {
		constructor: { value: CustomEvent, writable: true, configurable: true }
	});
	Object.setPrototypeOf(CustomEvent, Event);
	web.iface(CustomEvent, "CustomEvent", 1);
	web.members(CustomEvent.prototype, {
		get detail() {
			web.brand(details, this, "CustomEvent");
			return details.get(this);
		},
		initCustomEvent(type, bubbles = false, cancelable = false, detail = null) {
			web.brand(details, this, "CustomEvent");
			web.requireArgs(1, arguments.length, "Failed to execute 'initCustomEvent' on 'CustomEvent'");
			if (events.get(this).dispatching) return;
			Event.prototype.initEvent.call(this, type, bubbles, cancelable);
			details.set(this, detail);
		}
	});
	web.expose("CustomEvent", CustomEvent);

	// --- EventTarget ---

	var listenerLists = new WeakMap();

	function EventTarget() {
		web.requireNew(new.target, "EventTarget");
		listenerLists.set(this, []);
	}
	web.iface(EventTarget, "EventTarget", 0);

	// flatten: capture from a boolean or an options dictionary.
	function flattenOptions(options) {
		if (typeof options === "boolean") return { capture: options };
		if (options === undefined || options === null || (typeof options !== "object" && typeof options !== "function")) {
			return { capture: !!options };
		}
		return options;
	}

	web.members(EventTarget.prototype, {
		addEventListener(type, callback, options = undefined) {
			var list = web.brand(listenerLists, this, "EventTarget");
			web.requireArgs(2, arguments.length, "Failed to execute 'addEventListener' on 'EventTarget'");
			type = web.toDOMString(type);
			if (callback !== null && callback !== undefined && typeof callback !== "object" && typeof callback !== "function") {
				throw new TypeError("addEventListener: the listener is not an object");
			}
			var o = flattenOptions(options);
			var capture = !!o.capture, once = !!o.once, passive = !!o.passive;
			var signal = o.signal;
			if (signal !== undefined && !web.isAbortSignal(signal)) {
				throw new TypeError("addEventListener: signal is not an AbortSignal");
			}
			if (callback === null || callback === undefined) return;
			if (signal !== undefined && signalSlots.get(signal).aborted) return;
			for (var i = 0; i < list.length; i++) {
				var l = list[i];
				if (l.type === type && l.callback === callback && l.capture === capture) return;
			}
			// The listener holds its signal: a dependent one is held only weakly
			// by its sources, and must live while its abort could remove this.
			var listener = { type: type, callback: callback, capture: capture, once: once, passive: passive, removed: false, signal: signal };
			list.push(listener);
			listenersChanged(this);
			if (signal !== undefined) {
				var target = this;
				web.addAbortAlgorithm(signal, function () { removeListener(target, listener); });
			}
		},
		removeEventListener(type, callback, options = undefined) {
			web.brand(listenerLists, this, "EventTarget");
			web.requireArgs(2, arguments.length, "Failed to execute 'removeEventListener' on 'EventTarget'");
			type = web.toDOMString(type);
			var capture = !!flattenOptions(options).capture;
			var list = listenerLists.get(this);
			for (var i = 0; i < list.length; i++) {
				var l = list[i];
				if (l.type === type && l.callback === callback && l.capture === capture) {
					removeListener(this, l);
					return;
				}
			}
		},
		dispatchEvent(event) {
			web.brand(listenerLists, this, "EventTarget");
			web.requireArgs(1, arguments.length, "Failed to execute 'dispatchEvent' on 'EventTarget'");
			var e = web.brand(events, event, "Event");
			if (e.dispatching || !e.initialized) {
				throw new DOMException("The event is already being dispatched, or is not initialized", "InvalidStateError");
			}
			e.trusted = false;
			return dispatch(this, event);
		}
	});

	function removeListener(target, listener) {
		listener.removed = true;
		var list = listenerLists.get(target);
		var i = list.indexOf(listener);
		if (i >= 0) list.splice(i, 1);
		listenersChanged(target);
	}

	// listenersChanged runs after target's listeners change; set below, as
	// abort signals need to know.
	var listenersChanged = function () {};

	// dispatch is the DOM's dispatch algorithm for a target with no parent:
	// the capturing listeners at the target, then the others.
	function dispatch(target, event) {
		var e = events.get(event);
		e.dispatching = true;
		e.target = target;
		e.eventPhase = AT_TARGET;
		e.currentTarget = target;
		invoke(target, event, e, true);
		invoke(target, event, e, false);
		e.eventPhase = NONE;
		e.currentTarget = null;
		e.dispatching = false;
		e.stopPropagation = e.stopImmediate = false;
		return !e.canceled;
	}

	function invoke(target, event, e, capturing) {
		if (e.stopPropagation) return;
		var list = listenerLists.get(target).slice();
		for (var i = 0; i < list.length; i++) {
			var l = list[i];
			if (l.removed || l.type !== e.type || l.capture !== capturing) continue;
			if (l.once) removeListener(target, l);
			if (l.passive) e.inPassiveListener = true;
			try {
				var cb = l.callback;
				if (typeof cb === "function") {
					cb.call(e.currentTarget, event);
				} else {
					var handle = cb.handleEvent;
					if (typeof handle !== "function") throw new TypeError("handleEvent is not a function");
					handle.call(cb, event);
				}
			} catch (err) {
				web.reportError(err);
			}
			e.inPassiveListener = false;
			if (e.stopImmediate) break;
		}
	}

	// fireEvent dispatches a trusted event the platform raises.
	web.fireEvent = function (target, type) {
		return dispatch(target, new Event(type, undefined, trustedEvent));
	};

	// eventHandler defines an on<type> event handler attribute: its listener
	// takes its place in the list when first set, and keeps it.
	web.eventHandler = function (proto, type, slots, iface) {
		var handlers = new WeakMap();
		var d = {};
		Object.defineProperty(d, "on" + type, {
			get: Object.getOwnPropertyDescriptor({ get x() {
				web.brand(slots, this, iface);
				var h = handlers.get(this);
				return h ? h.value : null;
			} }, "x").get,
			set: Object.getOwnPropertyDescriptor({ set x(v) {
				web.brand(slots, this, iface);
				if (typeof v !== "object" && typeof v !== "function") v = null;
				var h = handlers.get(this);
				if (v === null) {
					if (h && h.listener) removeListener(this, h.listener);
					handlers.delete(this);
					return;
				}
				if (h && h.listener && !h.listener.removed) {
					h.value = v;
					return;
				}
				h = { value: v, listener: null };
				handlers.set(this, h);
				h.listener = {
					type: type, capture: false, once: false, passive: false, removed: false,
					callback: function (event) {
						if (typeof h.value !== "function") return;
						var ret = h.value.call(this, event);
						if (ret === false) setCanceled(events.get(event));
					}
				};
				listenerLists.get(this).push(h.listener);
				listenersChanged(this);
			} }, "x").set,
			enumerable: true,
			configurable: true
		});
		Object.defineProperty(Object.getOwnPropertyDescriptor(d, "on" + type).get, "name", { value: "get on" + type });
		Object.defineProperty(Object.getOwnPropertyDescriptor(d, "on" + type).set, "name", { value: "set on" + type });
		Object.defineProperty(proto, "on" + type, Object.getOwnPropertyDescriptor(d, "on" + type));
	};

	web.expose("EventTarget", EventTarget);

	// --- AbortSignal ---

	var signalSlots = new WeakMap();

	function AbortSignal() {
		throw new TypeError("Illegal constructor");
	}
	AbortSignal.prototype = Object.create(EventTarget.prototype, {
		constructor: { value: AbortSignal, writable: true, configurable: true }
	});
	Object.setPrototypeOf(AbortSignal, EventTarget);
	web.iface(AbortSignal, "AbortSignal", 0);

	function createSignal() {
		var s = Object.create(AbortSignal.prototype);
		listenerLists.set(s, []);
		signalSlots.set(s, { aborted: false, reason: undefined, algorithms: [], dependent: false, sources: [], dependents: [] });
		return s;
	}

	// A dependent signal is held by its sources only weakly (as the DOM
	// Standard has it), so one made per request doesn't live as long as a
	// long-lived source. Until it aborts, one with abort listeners is pinned
	// here instead, since its sources could still fire them. The platform keeps
	// one with abort algorithms reachable itself while they matter.
	var pinned = new Set();
	listenersChanged = function (target) {
		var s = signalSlots.get(target);
		if (s === undefined || !s.dependent) return;
		var listening = !s.aborted && listenerLists.get(target).some(function (l) { return l.type === "abort"; });
		if (listening) pinned.add(target);
		else pinned.delete(target);
	};

	web.isAbortSignal = function (v) { return signalSlots.has(v); };
	web.signalState = function (signal) { return signalSlots.get(signal); };

	// addAbortAlgorithm adds one of the signal's abort algorithms (run when it
	// aborts, before its abort event) and returns a function that removes it.
	web.addAbortAlgorithm = function (signal, fn) {
		var s = signalSlots.get(signal);
		if (s.aborted) return function () {};
		s.algorithms.push(fn);
		return function () {
			var i = s.algorithms.indexOf(fn);
			if (i >= 0) s.algorithms.splice(i, 1);
		};
	};

	// signalAbort is the DOM's "signal abort".
	function signalAbort(signal, reason) {
		var s = signalSlots.get(signal);
		if (s.aborted) return;
		s.aborted = true;
		s.reason = reason !== undefined ? reason : new DOMException("signal is aborted without reason", "AbortError");
		var dependents = [];
		s.dependents.forEach(function (ref) {
			var d = ref.deref();
			if (d === undefined) return;
			var ds = signalSlots.get(d);
			if (!ds.aborted) {
				ds.aborted = true;
				ds.reason = s.reason;
				dependents.push(d);
			}
		});
		s.dependents = [];
		runAbortSteps(signal);
		dependents.forEach(runAbortSteps);
	}

	function runAbortSteps(signal) {
		var s = signalSlots.get(signal);
		var algorithms = s.algorithms;
		s.algorithms = [];
		algorithms.forEach(function (fn) {
			try {
				fn();
			} catch (err) {
				web.reportError(err);
			}
		});
		web.fireEvent(signal, "abort");
		pinned.delete(signal);
	}

	function enforceRangeULongLong(v, what) {
		var x = +v;
		if (!isFinite(x)) throw new TypeError(what + " is not a finite number");
		x = x < 0 ? Math.ceil(x) : Math.floor(x);
		if (x < 0 || x > Number.MAX_SAFE_INTEGER) throw new TypeError(what + " is outside the range of unsigned long long");
		return x + 0; // no -0
	}

	web.members(AbortSignal, {
		abort(reason = undefined) {
			var s = createSignal();
			signalAbort(s, reason);
			return s;
		},
		timeout(milliseconds) {
			web.requireArgs(1, arguments.length, "Failed to execute 'timeout' on 'AbortSignal'");
			var ms = enforceRangeULongLong(milliseconds, "milliseconds");
			var s = createSignal();
			setTimeoutFn(function () {
				signalAbort(s, new DOMException("signal timed out", "TimeoutError"));
			}, ms);
			return s;
		},
		any(signals) {
			web.requireArgs(1, arguments.length, "Failed to execute 'any' on 'AbortSignal'");
			if (signals === null || (typeof signals !== "object" && typeof signals !== "function") ||
				typeof signals[Symbol.iterator] !== "function") {
				throw new TypeError("AbortSignal.any: signals is not a sequence");
			}
			var list = [];
			for (var it = signals[Symbol.iterator](), step; !(step = it.next()).done;) {
				if (!signalSlots.has(step.value)) throw new TypeError("AbortSignal.any: not an AbortSignal");
				list.push(step.value);
			}
			var result = createSignal();
			var rs = signalSlots.get(result);
			for (var i = 0; i < list.length; i++) {
				var ls = signalSlots.get(list[i]);
				if (ls.aborted) {
					rs.aborted = true;
					rs.reason = ls.reason;
					return result;
				}
			}
			rs.dependent = true;
			function addSource(src) {
				if (rs.sources.indexOf(src) >= 0) return;
				rs.sources.push(src);
				var ss = signalSlots.get(src);
				ss.dependents = ss.dependents.filter(function (ref) { return ref.deref() !== undefined; });
				ss.dependents.push(new WeakRef(result));
			}
			list.forEach(function (sig) {
				var ss = signalSlots.get(sig);
				if (!ss.dependent) addSource(sig);
				else ss.sources.forEach(addSource);
			});
			return result;
		}
	});
	web.members(AbortSignal.prototype, {
		get aborted() { return web.brand(signalSlots, this, "AbortSignal").aborted; },
		get reason() { return web.brand(signalSlots, this, "AbortSignal").reason; },
		throwIfAborted() {
			var s = web.brand(signalSlots, this, "AbortSignal");
			if (s.aborted) throw s.reason;
		}
	});
	web.eventHandler(AbortSignal.prototype, "abort", signalSlots, "AbortSignal");
	web.expose("AbortSignal", AbortSignal);

	// --- AbortController ---

	var controllers = new WeakMap();

	function AbortController() {
		web.requireNew(new.target, "AbortController");
		controllers.set(this, createSignal());
	}
	web.iface(AbortController, "AbortController", 0);
	web.members(AbortController.prototype, {
		get signal() { return web.brand(controllers, this, "AbortController"); },
		abort(reason = undefined) { signalAbort(web.brand(controllers, this, "AbortController"), reason); }
	});
	web.expose("AbortController", AbortController);
})();
