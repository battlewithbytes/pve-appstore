package engine

import (
	"fmt"
	"sort"
)

// ErrBusy is returned when another operation already holds an install or stack.
type ErrBusy struct {
	Key    string // e.g. "install:abc123"
	Holder string // what holds it: a job ID or an operation name
}

func (e *ErrBusy) Error() string {
	return fmt.Sprintf("%s is busy (%s); wait for it to finish", e.Key, e.Holder)
}

func installKey(id string) string { return "install:" + id }
func stackKey(id string) string   { return "stack:" + id }

// reserve claims every key for holder, or none of them. The returned release
// func is idempotent. Operations that read and then change an install (or its
// container) must hold its key from before the read until their result has been
// persisted, so two requests can never both pass preflight and then act on the
// same container.
func (e *Engine) reserve(holder string, keys ...string) (func(), error) {
	sorted := append([]string(nil), keys...)
	sort.Strings(sorted)

	e.opMu.Lock()
	defer e.opMu.Unlock()
	if e.ops == nil {
		e.ops = make(map[string]string)
	}
	for _, k := range sorted {
		if h, busy := e.ops[k]; busy {
			return nil, &ErrBusy{Key: k, Holder: h}
		}
	}
	for _, k := range sorted {
		e.ops[k] = holder
	}

	released := false
	return func() {
		e.opMu.Lock()
		defer e.opMu.Unlock()
		if released {
			return
		}
		released = true
		// Nobody else can take a key while it is held, so every key in
		// sorted is still ours (possibly renamed by rebind).
		for _, k := range sorted {
			delete(e.ops, k)
		}
	}, nil
}

// rebind changes the recorded holder of keys already held (used once a job ID
// exists for an operation that reserved under a provisional name).
func (e *Engine) rebind(from, to string, keys ...string) {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	for _, k := range keys {
		if e.ops[k] == from {
			e.ops[k] = to
		}
	}
}
