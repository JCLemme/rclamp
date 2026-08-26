# arclamp

Arclamp is a dynamic, programmable lighting controller. It's designed to allow creatives/artists maximum freedom to control a wide variety of lights across a physical space.

This is done by sticking together *shaders*, small programs written in Javascript, into a pipeline called a *scene*. 

Shaders ingest a light state - an array of per-color-per-channel brightness values - and emit a modified light state, which passes through other shaders, and at the end of the pipeline is fed to a *sink* (light transmitter, websocket, etc.).



## philosophy

The target environment for an Arclamp deployment is an artists' colony / programmers' retreat known as the Recurse Center. Internally there is a robust culture of hacking and openness, which will have implications for Arclamp's security model and flexibility.

### security and access control

We desire a little bit of protection and broad access controls; accordingly Arclamp requests are to be secured behind OAuth access tokens. (This, I believe, is the "OAuth resource server" model).

OAuth providers should be pluggable. We're only planning on supporting the Recurse OAuth setup, really, but I'd also like a "token" provider, where something (outside our scope) can mint long-lived access tokens for scripts to use to control the lights. This will also help in dev environments, so we don't need an OAuth flow to run the software locally.

There is no firm concept of "admin rights" or "access control" on top of that; the assumption is that if you are part of RC (and thus authenticated), you can touch anything. We all trust each other here. 

We should track user identity - who did what action when - for logging reasons. I understand the RC OAuth issues opaque tokens; you'll need to do some work with their introspection endpoint to cache these (in memory is fine).

### physical setup

The lights we control are not just an art piece - they're also the primary lights in the space. They come in two types at the moment: RGBCW reflector bulbs (BR30), and on-off spotlight bulbs (PAR30). We should be flexible as to what kinds of bulbs with what capabilities might be present in the future; in particular, what channels and bit depths are available and to what lights.

For the time being, we will map the bulbs as having one eight-bit channel per color (red, green, blue, cold [7000k], warm [2800k]). The spotlights are relay controlled, but for simplicity we will map them as having a single eight-bit "brightness" channel, with anything >=128 being "on" and lower being "off".

Bulbs are addressed by an ID, which for now is also an eight-bit value. (This might need to increase.)

While we don't need to strictly police what IDs are attempting to be set by what shaders, the backend should have an awareness of how many lights it controls and where they are. This can be stored in a plain JSON file alongside the app; wire this in but we won't use it for the time being.

### shaders

Shaders are Javascript programs. They run in their own processes, in a V8 sandbox, and can do anything that a programmer would expect from a JS application: keep and hold promises, make network requests, import libraries, the works.

The only requirement for a shader is to have an (pseudocode signature!) `State update(State prev, long current_time)` function. This will be called at ~100Hz (the *tick rate*) by the sandbox. `update()` takes the state of the lights as returned by the previous shader, does something to it, then returns that new state.

Shaders are not explicitly run in-phase; each sandbox process independently attempts to execute `update()` at the tick rate. States are cached between shaders - one shader can be faster/slower than its neighbors, and they will receive whatever the latest state was when it was set last - either dropping states if the previous shader is faster, or repeating them if it is slower.

Synchronization, then, is handled by timestamps. `update()` receives two: one is `current_time`, which is the wall-clock time in milliseconds when `update()` is called. The second is `initial_time`, which is the wall-clock time when the state proverbially "entered" the beginning of the scene.

The state object passed between shaders contains a serialized array of light IDs and color channel values, plus `initial_time`. This should deserialize within the JS context as an object containing `initial_time` and an array of light values; we may change this later.

For setup purposes, the whole script should be "run" in the V8 context before `update()` starts being called (if this makes sense) - it will give the script time to set initial state, whatever it needs to do. 

Also, a note on promises in shaders: `update()` is **not** an async function; it must always return a light state. The intention is to allow `update()` to poll a promise set by a timer, or network request in flight - it can kick off the request, then check the state of it over the next few `update()` calls to see when it finishes.

### sandboxes...

The *sandbox* that a shader lives in is responsible for keeping it happy and healthy. Each sandbox is a separate process that ferries light state between stdin, the shader's `update()`, and stdout.

Sandboxes are responsible for running the microticks/event loop in V8, performing garbage collection, calling `update()`, checking and exiting on error, etc.

The state format passed between sandboxes should be a packed binary format; we want to optimize on parse speed, and we can assume all sandboxes will be the same version, and thus be aware of the wire format implicitly.

### ...and the orchestrator

The *orchestrator* starts and manages sandboxes. It is responsible, additionally, for caching intermediate light state between sandboxes, reloading sandboxes when code changes, and healing the pipeline when a sandbox crashes (probably by joining the in/out of the prior and following sandboxes together).

Shaders can also be *muted* by the orchestrator; this bypasses them in the pipeline by connecting its neighbors together. This lets a user quickly turn a shader on/off without needing to delete and recreate it.

### the scene

The pipeline of sandboxes managed by the orchestrator is referred to as the *scene*. Shaders can be created, deleted, updated, and rearranged in this pipeline.

The first element of the scene, the *roomtone shader*, is special; it's run by the orchestrator directly, and is not JS/does not run in a sandbox. Its job is to generate a new, blank light state every tick, setting all the lights to a predefined value and setting `initial_time` to the current wall-clock time.

The roomtone shader's predefined light state can be set manually (via API, more detail later), but can't be animated (of course) or deleted. The goal is to have the roomtone shader be the "default state" of the lights, a fallback value for when the lights are supposed to be acting as a light source and not as an art piece.

### sinks

Lights are outputted to *sinks* at the far end of the scene pipeline. This is the squishiest part of the spec right now. I want at least three to start: a fake sink for testing that just logs; a Websocket sink that lets users stream the current state of the lights back to their computers; and a sink that sends light state out over the custom transmitter we have.

We don't have the full specs of the transmitter yet so whatever you design should be flexible enough that we can adapt it in later.



## api surface

All requests must be authenticated via access token (OAuth or whatever we come up with for service tokens). 

Following is a loose mapping of API endpoints - open to change.

<root>/v1/                      
          scene             GET (returns all shaders in order), DELETE (deletes all shaders except roomtone), SOMETHING WEBSOCKET GOES HERE
          shader            POST (takes JS/parameters, returns shader object with ID)
          shader/{id}       GET (returns shader object), PUT (updates shader in place), DELETE (removes shader)
          lights            GET (returns all lights from config)

Shader POSTs and PUTs take a blob of Javascript as a string.
Shader IDs are separate from their position in the scene - a monotonic updating integer is fine. This lets API callers refer to the same scene even if it's been rearranged.
Rearranging ergonomics should be per-shader moves, with the ability to pick a new index (shoving others out of the way) or a sentinel "top/bottom" index value.
The roomtone shader is always shader ID 0 and position 0, and instead of taking Javascript, takes either an array of light IDs and colors, or a single color that gets applied to all the lights.
Shaders should record who created them and when, and who last modified them and when.



## technical choices

The backend will be written in clean, idiomatic Golang. Use as much of the standard library as possible and fill in the blanks with sensible, widely-used, and well-supported libraries. 

We'll be using gorilla/websocket for websocket support, and tommie/v8go for V8.

Don't make a new endpoint to control roomtone! It gets a permanent shader ID for a reason!


## open questions

* API calls to rearrange shaders: what should this look like.

* How fast/cheap is it to deploy sandboxes? If it's slow, we might have to write sandboxes to be long-living: able to update their JS script, report and restart on JS errors, etc. If it's near instant, it could be simpler, with us just throwing out and recreating sandboxes when they need to change or restart.

