package sandbox

// Streaming fetch bodies. fetch() resolves once the response headers arrive;
// the body then streams on the fetch's worker into a small per-body buffer
// that the platform's byte ReadableStream (web/fetch.js) pulls from. The
// worker stops reading while the buffer is full, so a shader that reads
// slowly slows the server down through TCP instead of growing memory; bytes
// are never dropped, as a gap would corrupt the stream.
//
// Go owns the I/O and the buffer; the platform owns the stream and every
// promise. Go only tells it, through __arclamp_body_wake(id), that a body has
// something new: bytes, its end, or an error. Bytes cross through a
// SharedArrayBuffer the platform passes in, because v8go can hand Go a
// writable view of one but can't make an ArrayBuffer out of Go bytes.

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	v8 "github.com/tommie/v8go"
)

const (
	// bodyBufCap is how many unread bytes one body holds in Go before its
	// worker stops reading the network.
	bodyBufCap = 64 << 10
	// bodyChunk is the size of one read from the network.
	bodyChunk = 16 << 10
	// maxOpenFetches caps the fetches a sandbox has open at once: in flight,
	// or with a body the shader hasn't read to the end or cancelled. Each
	// holds a connection and up to bodyBufCap of buffer. More wait their turn
	// (r.queued), as a browser's wait for a connection.
	maxOpenFetches = 64
)

// fetchClient is shared by every fetch so connections pool. It sets no
// overall deadline, since a streamed body stays open for as long as the
// shader keeps reading it: FetchTimeout bounds connecting and waiting for the
// response headers, and TCP keepalives find a peer that went away mid-body
// (about 30 s: 15 s idle, then 3 probes 5 s apart).
var fetchClient = &http.Client{Transport: newFetchTransport()}

func newFetchTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = FetchTimeout
	t.DialContext = (&net.Dialer{
		Timeout: FetchTimeout,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable:   true,
			Idle:     15 * time.Second,
			Interval: 5 * time.Second,
			Count:    3,
		},
	}).DialContext
	return t
}

// fetchBody is one response body. Its worker appends to buf while there is
// room, and the V8 thread drains it in bodyReadCallback. mu guards everything
// but id and woken.
type fetchBody struct {
	id     int64
	mu     sync.Mutex
	room   *sync.Cond // signalled when buf drains or the body fails or closes
	buf    []byte
	eof    bool
	err    string // "Aborted" or the network error; set once
	closed bool   // the shader is done with it, or a reload abandoned it
	// woken is set while a wake for this body is queued, so wakes coalesce
	// to one per delivery.
	woken atomic.Bool
}

func newFetchBody(id int64) *fetchBody {
	b := &fetchBody{id: id}
	b.room = sync.NewCond(&b.mu)
	return b
}

// pump reads the response body into b, on the fetch's worker, until the body
// ends, fails or closes. ctx is the fetch's context: cancelling it (abort,
// AbortSignal.timeout(), cancel, reload) unblocks a read in progress.
func (r *Runner) pump(ctx context.Context, b *fetchBody, body io.Reader) {
	chunk := make([]byte, bodyChunk)
	for {
		b.mu.Lock()
		for len(b.buf) >= bodyBufCap && !b.closed && b.err == "" {
			b.room.Wait()
		}
		stop := b.closed || b.err != ""
		b.mu.Unlock()
		if stop {
			return
		}
		n, err := body.Read(chunk)
		b.mu.Lock()
		if n > 0 && !b.closed {
			b.buf = append(b.buf, chunk[:n]...)
		}
		if err == io.EOF {
			b.eof = true
		} else if err != nil && b.err == "" {
			b.err, _ = fetchError(ctx, err)
		}
		done := b.eof || b.err != "" || b.closed
		b.mu.Unlock()
		if n > 0 || done {
			r.wake(b)
		}
		if done {
			return
		}
	}
}

// wake tells the Run loop that b has something new for the shader. Fetch
// workers only.
func (r *Runner) wake(b *fetchBody) {
	if !b.woken.CompareAndSwap(false, true) {
		return
	}
	select {
	case r.bodyWake <- b:
	case <-r.watchStop: // Run has returned
	}
}

// deliverWakes delivers the wakes queued when it starts, each as its own task
// with its microtasks. Wakes queued meanwhile wait for the next pass, so a
// fast stream can't starve update() and the timers.
func (r *Runner) deliverWakes() {
	for n := len(r.bodyWake); n > 0; n-- {
		r.deliverWake(<-r.bodyWake)
	}
}

// deliverWake runs the platform's __arclamp_body_wake(id), which reads what
// b has into the body's stream.
func (r *Runner) deliverWake(b *fetchBody) {
	if r.bodies[b.id] != b || r.poisoned() {
		return // freed since the wake was queued: read to its end, cancelled, reloaded
	}
	b.woken.Store(false) // before JS reads, so bytes landing mid-read wake it again
	fv := r.get(r.global, "__arclamp_body_wake")
	if fv == nil || !fv.IsFunction() {
		return // no platform fetch (never, outside tests that replace it)
	}
	fn, _ := fv.AsFunction()
	idv, _ := v8.NewValue(r.iso, float64(b.id))
	r.retire(idv)
	r.drainMicrotasks(func() {
		res, err := fn.Call(r.global, idv)
		r.retire(res)
		if err != nil {
			r.logErrorf("fetch body error: %v", err)
			r.poisonIfTerminated(err)
		}
	})
}

// freeBody drops a body the shader is done with (read to its end, failed,
// cancelled): its worker stops, its connection closes, and its fetch leaves
// its controller. V8 thread only.
func (r *Runner) freeBody(b *fetchBody) {
	b.close()
	delete(r.bodies, b.id)
	r.finishFetch(b.id)
}

// close stops the body's worker and drops its buffer.
func (b *fetchBody) close() {
	b.mu.Lock()
	b.closed = true
	b.buf = nil
	b.room.Broadcast()
	b.mu.Unlock()
}

// finishFetch ends a fetch: its context is cancelled, which closes the
// connection if the body was still open, and a queued fetch takes its place.
// V8 thread only.
func (r *Runner) finishFetch(id int64) {
	if cancel, ok := r.inflight[id]; ok {
		cancel()
		delete(r.inflight, id)
	}
	for len(r.queued) > 0 && len(r.inflight) < maxOpenFetches {
		job := r.queued[0]
		r.queued = r.queued[1:]
		r.startFetch(job)
	}
}

// bodyReadCallback implements __arclamp_body_read(id, scratch, max): it copies
// up to max of the body's buffered bytes into the scratch SharedArrayBuffer
// and returns how many. 0 means nothing yet (a wake follows when there is),
// -1 the end of the body. A failed body throws its error. The end and a
// failure free the body.
func (r *Runner) bodyReadCallback(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
	args := info.Args()
	if len(args) < 2 || !args[0].IsNumber() || !args[1].IsSharedArrayBuffer() {
		return nil, r.typeError("body read: body id and SharedArrayBuffer required")
	}
	b := r.bodies[args[0].Integer()]
	if b == nil {
		return v8.NewValue(r.iso, int32(-1)) // already freed
	}
	dst, release, err := args[1].SharedArrayBufferGetContents()
	if err != nil {
		return nil, r.typeError("body read: " + err.Error())
	}
	defer release()
	if len(args) > 2 && args[2].IsNumber() {
		if max := args[2].Integer(); max >= 0 && max < int64(len(dst)) {
			dst = dst[:max]
		}
	}
	b.mu.Lock()
	failed := b.err
	n := 0
	if failed == "" {
		n = copy(dst, b.buf)
		b.buf = append(b.buf[:0], b.buf[n:]...)
		b.room.Signal()
	}
	end := failed == "" && b.eof && len(b.buf) == 0
	b.mu.Unlock()
	switch {
	case failed != "":
		r.freeBody(b)
		return nil, r.typeError(failed)
	case n > 0:
		return v8.NewValue(r.iso, int32(n))
	case end:
		r.freeBody(b)
		return v8.NewValue(r.iso, int32(-1))
	}
	return v8.NewValue(r.iso, int32(0))
}

// bodyCancelCallback implements __arclamp_body_cancel(id): the stream was
// cancelled before its end (or the response has a null body), so its
// connection closes. Idempotent.
func (r *Runner) bodyCancelCallback(info *v8.FunctionCallbackInfo) *v8.Value {
	args := info.Args()
	if len(args) > 0 && args[0].IsNumber() {
		if b := r.bodies[args[0].Integer()]; b != nil {
			r.freeBody(b)
		}
	}
	return nil
}
