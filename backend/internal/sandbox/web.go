package sandbox

// The sandbox's web platform layer: the standard APIs a shader gets as
// globals (DOMException, Event, EventTarget, AbortController, AbortSignal,
// the Streams classes, TextEncoder, TextDecoder and their streams, fetch).
// They are JS over this package's Go bridges and ship inside the sandbox
// binary, so they always match the bridges they call; the prelude (§5.6) is
// for arclamp's own helpers. They run once, when the context is created,
// before any shader: a reload re-runs only the prelude and the shader.

import (
	"embed"
	"fmt"
)

//go:embed web/dom.js web/streams.js web/streams-spec.js web/encoding.js web/fetch.js
var webFS embed.FS

// webScripts in load order: each builds on the ones before it.
var webScripts = []string{"dom.js", "streams.js", "streams-spec.js", "encoding.js", "fetch.js"}

func (r *Runner) loadWeb() error {
	for _, name := range webScripts {
		src, err := webFS.ReadFile("web/" + name)
		if err != nil {
			return err
		}
		v, err := r.ctx.RunScript(string(src), "arclamp:web/"+name)
		if err != nil {
			return fmt.Errorf("web/%s: %w", name, err)
		}
		v.Release()
	}
	r.releaseRetired()
	return nil
}
