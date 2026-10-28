package scene

import (
	"context"
	"errors"

	"arclamp/internal/codec"
)

// Eval errors. A JS exception is not one of these: it comes back as an
// EvalResult with OK false.
var (
	ErrNotFound  = errors.New("no such shader")
	ErrRoomtone  = errors.New("roomtone has no sandbox")
	ErrNoSandbox = errors.New("shader has no live sandbox")
	ErrBusy      = errors.New("sandbox eval queue full")
)

// EvalResult is one statement's outcome in a shader's sandbox. Value is the
// JSON (or V8 detail string) of the completion value when OK, else the
// thrown error's message. Truncated reports the sandbox cut Value to its cap.
type EvalResult struct {
	OK        bool
	Value     string
	Truncated bool
}

// evalReq is one eval in flight. reply has room for exactly one answer, so
// the worker never blocks delivering it, even after the caller gave up.
type evalReq struct {
	code  string
	reply chan evalReply
	frame int64 // a scheduled eval's frame (ms since 1970; Tx.EvalForFrame), else 0
}

type evalReply struct {
	res EvalResult
	err error
}

func (q *evalReq) answer(res EvalResult, err error) {
	q.reply <- evalReply{res: res, err: err}
}

// Eval runs code in the live sandbox of shader id — the same context its
// update() runs in — and waits for the result or ctx. The statement changes
// live state only: the stored script is untouched and a respawn discards it.
func (m *Manager) Eval(ctx context.Context, id int64, code string) (EvalResult, error) {
	m.mu.Lock()
	n := m.nodeAt(id)
	var w *worker
	if n != nil {
		w = n.w
	}
	m.mu.Unlock()
	switch {
	case n == nil:
		return EvalResult{}, ErrNotFound
	case n.isRoom:
		return EvalResult{}, ErrRoomtone
	case w == nil:
		return EvalResult{}, ErrNoSandbox
	}
	q := &evalReq{code: code, reply: make(chan evalReply, 1)}
	w.sendEval(q)
	return w.await(ctx, q)
}

// PendingEval is an eval queued for a frame (Tx.EvalForFrame): Wait has its
// outcome once the sandbox has run it.
type PendingEval struct {
	w *worker
	q *evalReq
}

// Wait is the eval's outcome, or ctx's error if that ends first.
func (p *PendingEval) Wait(ctx context.Context) (EvalResult, error) {
	return p.w.await(ctx, p.q)
}

// evalForFrameLocked queues code for shader id's sandbox, to run before its
// render of frame (Tx.EvalForFrame). Caller holds m.mu.
func (m *Manager) evalForFrameLocked(id int64, code string, frame int64) (*PendingEval, error) {
	n := m.nodeAt(id)
	switch {
	case n == nil:
		return nil, ErrNotFound
	case n.isRoom:
		return nil, ErrRoomtone
	case n.w == nil:
		return nil, ErrNoSandbox
	}
	q := &evalReq{code: code, reply: make(chan evalReply, 1), frame: frame}
	n.w.sendFrameEval(q)
	return &PendingEval{w: n.w, q: q}, nil
}

// await waits for q's answer, the worker's exit, or ctx.
func (w *worker) await(ctx context.Context, q *evalReq) (EvalResult, error) {
	select {
	case rep := <-q.reply:
		return rep.res, rep.err
	case <-w.done:
		// The worker exited; it may have answered on its way out.
		select {
		case rep := <-q.reply:
			return rep.res, rep.err
		default:
			return EvalResult{}, ErrNoSandbox
		}
	case <-ctx.Done():
		return EvalResult{}, ctx.Err()
	}
}

// sendEval queues an eval for the run loop, which owns the sandbox pipe.
// Same lossless queue + wake as sendCmd.
func (w *worker) sendEval(q *evalReq) {
	w.qmu.Lock()
	w.evalQ = append(w.evalQ, q)
	w.qmu.Unlock()
	select {
	case w.ctrl <- struct{}{}:
	default:
	}
}

// sendFrameEval queues a scheduled eval for its frame (frameEvalQ).
func (w *worker) sendFrameEval(q *evalReq) {
	w.qmu.Lock()
	w.frameEvalQ = append(w.frameEvalQ, q)
	w.qmu.Unlock()
	select {
	case w.ctrl <- struct{}{}:
	default:
	}
}

// dispatchEvals writes every queued eval to the current process (run loop
// only).
func (w *worker) dispatchEvals() {
	w.qmu.Lock()
	qs := w.evalQ
	w.evalQ = nil
	w.qmu.Unlock()
	w.dispatch(qs)
}

// dispatchFrameEvals writes the scheduled evals for frames up to upTo, in
// the order they were queued, keeping the rest for their own frames (run
// loop only).
func (w *worker) dispatchFrameEvals(upTo int64) {
	w.qmu.Lock()
	var qs []*evalReq
	var kept []*evalReq
	for _, q := range w.frameEvalQ {
		if q.frame <= upTo {
			qs = append(qs, q)
		} else {
			kept = append(kept, q)
		}
	}
	w.frameEvalQ = kept
	w.qmu.Unlock()
	w.dispatch(qs)
}

// dispatch writes evals to the current process (run loop only). With no
// process (backoff pending, start failure) each fails at once rather than
// waiting for a spawn that may never come.
func (w *worker) dispatch(qs []*evalReq) {
	for _, q := range qs {
		if w.proc == nil {
			q.answer(EvalResult{}, ErrNoSandbox)
			continue
		}
		w.evalSeq++
		if w.evalPending == nil {
			w.evalPending = map[uint32]*evalReq{}
		}
		w.evalPending[w.evalSeq] = q
		w.write(codec.TypeEval, codec.EvalPayload(w.evalSeq, q.code))
	}
}

// handleEvalResp routes an EVAL_RESP to its caller. Ids are never reused
// within a worker, so a late answer from a replaced process matches nothing.
func (w *worker) handleEvalResp(p []byte) {
	id, flags, msg, err := codec.ParseEvalResp(p)
	if err != nil {
		w.mgr.Logger.Warn("bad eval response frame", "shader", w.n.id, "err", err)
		return
	}
	q, ok := w.evalPending[id]
	if !ok {
		return
	}
	delete(w.evalPending, id)
	if flags&codec.EvalBusy != 0 {
		q.answer(EvalResult{}, ErrBusy)
		return
	}
	q.answer(EvalResult{
		OK:        flags&codec.EvalOK != 0,
		Value:     msg,
		Truncated: flags&codec.EvalTruncated != 0,
	}, nil)
}

// failEvals fails every eval written to the process being torn down: it will
// never answer.
func (w *worker) failEvals() {
	for id, q := range w.evalPending {
		q.answer(EvalResult{}, ErrNoSandbox)
		delete(w.evalPending, id)
	}
}
