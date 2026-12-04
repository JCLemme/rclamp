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
	"bufio"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"hash"
	"io"
	"net"
	"net/http"
	"strings"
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
// (about 30 s: 15 s idle, then 3 probes 5 s apart). It follows no redirects
// (the platform does, as Fetch says) and leaves content codings to
// decodeContent, so the response headers stay as the server sent them.
var fetchClient = &http.Client{Transport: newFetchTransport(false), CheckRedirect: noRedirects}

// freshFetchClient makes each request on a connection of its own, for the
// retry Fetch makes after a 421 (Misdirected Request).
var freshFetchClient = &http.Client{Transport: newFetchTransport(true), CheckRedirect: noRedirects}

func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func newFetchTransport(fresh bool) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DisableCompression = true
	t.DisableKeepAlives = fresh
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
	for n := len(r.uploadWake); n > 0; n-- {
		r.deliverUploadWake(<-r.uploadWake, true)
	}
	nudges := r.uploadNudge
	r.uploadNudge = nil
	for _, u := range nudges {
		r.deliverUploadWake(u, false)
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
	// The upload stays listed until the platform next writes (and hears -1)
	// or ends it, so the nudge closeUpload leaves reaches it.
	if u := r.uploads[id]; u != nil {
		r.closeUpload(u)
	}
	delete(r.keepalive, id)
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

// --- content codings ---

// decodeContent is the response body with its content codings (gzip and
// deflate, which fetchClient's Accept-Encoding offers) undone, as a browser
// does while keeping Content-Encoding and Content-Length as sent. A body in a
// coding it doesn't know stays as it is.
func decodeContent(resp *http.Response) io.Reader {
	var codings []string
	for _, v := range resp.Header.Values("Content-Encoding") {
		for _, c := range strings.Split(v, ",") {
			if c = strings.ToLower(strings.TrimSpace(c)); c != "" && c != "identity" {
				codings = append(codings, c)
			}
		}
	}
	for _, c := range codings {
		if c != "gzip" && c != "x-gzip" && c != "deflate" {
			return resp.Body
		}
	}
	var body io.Reader = resp.Body
	for i := len(codings) - 1; i >= 0; i-- {
		body = &contentDecoder{src: bufio.NewReader(body), coding: codings[i]}
	}
	return body
}

// contentDecoder undoes one content coding. It starts at the first read, so an
// empty body (a HEAD, a 204) is just empty.
type contentDecoder struct {
	src    *bufio.Reader
	coding string
	dec    io.Reader
}

func (d *contentDecoder) Read(p []byte) (int, error) {
	if d.dec == nil {
		head, err := d.src.Peek(2)
		if len(head) == 0 {
			return 0, err
		}
		switch {
		case d.coding != "deflate":
			zr, err := gzip.NewReader(d.src)
			if err != nil {
				return 0, err
			}
			d.dec = zr
		case len(head) == 2 && head[0]&0x0F == 8 && (uint16(head[0])<<8|uint16(head[1]))%31 == 0:
			zr, err := zlib.NewReader(d.src)
			if err != nil {
				return 0, err
			}
			d.dec = zr
		default:
			d.dec = flate.NewReader(d.src) // raw deflate, as some servers send it
		}
	}
	return d.dec.Read(p)
}

// --- streamed request bodies ---

// uploadBufCap is how many bytes of a streamed request body Go holds before
// the platform waits for its worker to send them.
const uploadBufCap = 64 << 10

var errUploadClosed = errors.New("the request body was closed")

// fetchUpload is a request body the platform streams (a ReadableStream body):
// the V8 thread appends in uploadWriteCallback, and the fetch's worker reads
// it as the request's body. mu guards everything but id, r, started and
// woken.
type fetchUpload struct {
	id      int64
	r       *Runner
	started bool // its fetch has a worker (V8 thread only); until then it takes no bytes
	mu      sync.Mutex
	data    *sync.Cond // signalled when buf gains bytes or the upload ends or closes
	buf     []byte
	eof     bool
	err     string // the stream's failure, which fails the request
	closed  bool   // the worker is done with it: the request finished or failed
	full    bool   // a write found buf full, so the platform waits for a wake
	woken   atomic.Bool
}

func newFetchUpload(r *Runner) *fetchUpload {
	u := &fetchUpload{r: r}
	u.data = sync.NewCond(&u.mu)
	return u
}

// Read is the request body's read, on the fetch's worker.
func (u *fetchUpload) Read(p []byte) (int, error) {
	u.mu.Lock()
	for len(u.buf) == 0 && !u.eof && u.err == "" && !u.closed {
		u.data.Wait()
	}
	if u.closed {
		u.mu.Unlock()
		return 0, errUploadClosed
	}
	if len(u.buf) == 0 {
		err := io.EOF
		if u.err != "" {
			err = errors.New(u.err)
		}
		u.mu.Unlock()
		return 0, err
	}
	n := copy(p, u.buf)
	u.buf = append(u.buf[:0], u.buf[n:]...)
	wake := u.full && len(u.buf) < uploadBufCap
	if wake {
		u.full = false
	}
	u.mu.Unlock()
	if wake {
		u.r.wakeUpload(u)
	}
	return n, nil
}

// close ends the upload from Go's side, and reports whether it was open.
func (u *fetchUpload) close() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	was := u.closed
	u.closed = true
	u.buf = nil
	u.data.Broadcast()
	return !was
}

// Close is the transport closing the request's body, done with it, on the
// fetch's worker: a platform waiting to write is woken, to find it closed.
func (u *fetchUpload) Close() error {
	if u.close() {
		u.r.wakeUpload(u)
	}
	return nil
}

// closeUpload ends u from the V8 thread, as a fetch finishes. The V8 thread
// is what drains uploadWake, so it can't send on it: the wake waits in
// uploadNudge for deliverWakes instead.
func (r *Runner) closeUpload(u *fetchUpload) {
	if u.close() {
		r.uploadNudge = append(r.uploadNudge, u)
	}
}

// wakeUpload tells the Run loop that u has room again, or closed. Fetch
// workers only: each in-flight upload has at most one wake queued, so the
// channel never fills.
func (r *Runner) wakeUpload(u *fetchUpload) {
	if !u.woken.CompareAndSwap(false, true) {
		return
	}
	select {
	case r.uploadWake <- u:
	case <-r.watchStop: // Run has returned
	}
}

// deliverUploadWake runs the platform's __arclamp_upload_wake(id), which
// writes the next of the stream's bytes. queued is whether the wake came
// through uploadWake (and so may be queued again).
func (r *Runner) deliverUploadWake(u *fetchUpload, queued bool) {
	if r.uploads[u.id] != u || r.poisoned() {
		return // ended, or its script reloaded, since the wake was queued
	}
	if queued {
		u.woken.Store(false)
	}
	fv := r.get(r.global, "__arclamp_upload_wake")
	if fv == nil || !fv.IsFunction() {
		return
	}
	fn, _ := fv.AsFunction()
	idv, _ := v8.NewValue(r.iso, float64(u.id))
	r.retire(idv)
	r.drainMicrotasks(func() {
		res, err := fn.Call(r.global, idv)
		r.retire(res)
		if err != nil {
			r.logErrorf("fetch upload error: %v", err)
			r.poisonIfTerminated(err)
		}
	})
}

// uploadWriteCallback implements __arclamp_upload_write(id, scratch, n): it
// appends the first n bytes of the scratch SharedArrayBuffer to the upload
// and returns 1, or 0 if it took nothing (its fetch is still queued), or -1
// if the request is done with its body. Either way the platform then waits
// for __arclamp_upload_wake: the next Run pass if the buffer has room, once
// the worker has read some if it is full, once the fetch starts if queued.
// One write a wake keeps a stream that is always ready from holding the V8
// thread in one long run of microtasks.
func (r *Runner) uploadWriteCallback(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
	args := info.Args()
	if len(args) < 3 || !args[0].IsNumber() || !args[1].IsSharedArrayBuffer() || !args[2].IsNumber() {
		return nil, r.typeError("upload write: id, SharedArrayBuffer and length required")
	}
	id := args[0].Integer()
	u := r.uploads[id]
	if u == nil {
		return v8.NewValue(r.iso, int32(-1))
	}
	src, release, err := args[1].SharedArrayBufferGetContents()
	if err != nil {
		return nil, r.typeError("upload write: " + err.Error())
	}
	defer release()
	n := args[2].Integer()
	if n < 0 || n > int64(len(src)) {
		return nil, r.typeError("upload write: length out of range")
	}
	u.mu.Lock()
	closed := u.closed
	if !closed && u.started {
		u.buf = append(u.buf, src[:n]...)
		u.full = len(u.buf) >= uploadBufCap // Read wakes it once there is room
		u.data.Signal()
	}
	full := u.full
	u.mu.Unlock()
	switch {
	case closed:
		delete(r.uploads, id)
		return v8.NewValue(r.iso, int32(-1))
	case !u.started:
		return v8.NewValue(r.iso, int32(0)) // startFetch nudges it
	case !full:
		r.uploadNudge = append(r.uploadNudge, u)
	}
	return v8.NewValue(r.iso, int32(1))
}

// uploadEndCallback implements __arclamp_upload_end(id, error): the stream
// has ended, or (a non-empty error) failed, which fails the request.
func (r *Runner) uploadEndCallback(info *v8.FunctionCallbackInfo) *v8.Value {
	args := info.Args()
	if len(args) < 1 || !args[0].IsNumber() {
		return nil
	}
	id := args[0].Integer()
	u := r.uploads[id]
	if u == nil {
		return nil
	}
	delete(r.uploads, id)
	u.mu.Lock()
	if len(args) > 1 && args[1].IsString() && args[1].String() != "" {
		u.err = args[1].String()
	} else {
		u.eof = true
	}
	u.data.Broadcast()
	u.mu.Unlock()
	return nil
}

// --- Subresource Integrity ---

// digestCallback implements __arclamp_digest(alg, scratch, n): the base64
// SHA-256, SHA-384 or SHA-512 digest of the first n bytes of scratch.
func (r *Runner) digestCallback(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
	args := info.Args()
	if len(args) < 3 || !args[1].IsSharedArrayBuffer() || !args[2].IsNumber() {
		return nil, r.typeError("digest: algorithm, SharedArrayBuffer and length required")
	}
	src, release, err := args[1].SharedArrayBufferGetContents()
	if err != nil {
		return nil, r.typeError("digest: " + err.Error())
	}
	defer release()
	n := args[2].Integer()
	if n < 0 || n > int64(len(src)) {
		return nil, r.typeError("digest: length out of range")
	}
	var h hash.Hash
	switch args[0].String() {
	case "sha256":
		h = sha256.New()
	case "sha384":
		h = sha512.New384()
	case "sha512":
		h = sha512.New()
	default:
		return nil, r.typeError("digest: unknown algorithm")
	}
	h.Write(src[:n])
	return v8.NewValue(r.iso, base64.StdEncoding.EncodeToString(h.Sum(nil)))
}
