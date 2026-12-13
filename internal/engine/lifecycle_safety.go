package engine

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// retrySleep pauses between destroy attempts; tests replace it.
var retrySleep = time.Sleep

const destroyAttempts = 5

// ErrRefused is returned when an operation is refused because it would destroy
// data the caller has not agreed to lose, or that the appstore cannot protect.
type ErrRefused struct {
	Reason string
}

func (e *ErrRefused) Error() string { return e.Reason }

// managedVolumeNames returns the names of Proxmox-managed volumes (type
// "volume") among mps. Bind mounts live on the host and survive a destroy.
func managedVolumeNames(mps []MountPoint) []string {
	var names []string
	for _, mp := range mps {
		if mp.Type == "volume" {
			names = append(names, mp.Name)
		}
	}
	return names
}

// refuseManagedVolumes refuses an operation that would destroy a container
// holding managed volumes.
//
// Detaching a volume does not protect it: Proxmox turns a deleted mpN into
// unusedN, and destroying the container frees every volume it owns, unused ones
// included (PVE::LXC::destroy_lxc_container). Until volumes can be handed to a
// replacement container, the only safe answer is to refuse before touching
// anything.
func refuseManagedVolumes(op string, mps []MountPoint) error {
	names := managedVolumeNames(mps)
	if len(names) == 0 {
		return nil
	}
	return &ErrRefused{Reason: fmt.Sprintf(
		"refusing to %s: it would destroy the data in managed volume(s) %s. "+
			"Proxmox deletes a container's volumes when the container is destroyed, even after "+
			"they are detached, so the appstore cannot preserve them across a rebuild yet. "+
			"Back up the data first, or wait for volume-preserving rebuilds",
		op, strings.Join(names, ", "))}
}

// requireDataLossAck refuses a rebuild that the caller has not confirmed. A
// rebuild destroys the old container's root filesystem, and with it any state
// the app keeps there (databases, settings, downloaded models...).
func requireDataLossAck(op string, ack bool) error {
	if ack {
		return nil
	}
	return &ErrRefused{Reason: fmt.Sprintf(
		"%s destroys the current container and everything stored in its root filesystem; "+
			"resend with acknowledge_data_loss=true to confirm", op)}
}

var volumeKeyRe = regexp.MustCompile(`^(mp|unused)\d+$`)

// configManagedVolumes lists the managed volumes referenced by a container
// config (mpN or unusedN whose source is a storage volume, not a host path).
func configManagedVolumes(cfg map[string]interface{}) []string {
	var vols []string
	for k, v := range cfg {
		if !volumeKeyRe.MatchString(k) {
			continue
		}
		s, ok := v.(string)
		if !ok {
			continue
		}
		src := strings.SplitN(s, ",", 2)[0]
		if strings.HasPrefix(src, "/") {
			continue // bind mount or device: not freed by destroy
		}
		vols = append(vols, k+"="+src)
	}
	sort.Strings(vols)
	return vols
}

// destroyWithRetry destroys ctid, treating "already gone" as success. ctx should
// not be cancellable: an interrupted destroy leaves the container half-removed.
func (e *Engine) destroyWithRetry(ctx context.Context, ctid int, warn func(string, ...interface{})) error {
	var err error
	for attempt := 0; attempt < destroyAttempts; attempt++ {
		if attempt > 0 {
			retrySleep(3 * time.Second)
		}
		err = e.cm.Destroy(ctx, ctid)
		if err == nil || isContainerGone(err) {
			return nil
		}
		warn("Destroy attempt %d for CT %d failed: %v", attempt+1, ctid, err)
	}
	return err
}

// errCancelledBeforeDestroy reports that a job was cancelled while preparing
// to destroy a container, before anything was destroyed.
var errCancelledBeforeDestroy = errors.New("cancelled before the container was touched")

// liveManagedVolumes lists every storage volume that destroying ctid would
// free: those in the applied config and those in the pending view (pending
// additions), so a pending deletion cannot hide a volume that is still
// attached. gone reports that the container no longer exists.
func (e *Engine) liveManagedVolumes(ctx context.Context, ctid int) (vols []string, gone bool, err error) {
	current, err := e.cm.GetConfigCurrent(ctx, ctid)
	if err != nil {
		if isContainerGone(err) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("reading current config of CT %d: %w", ctid, err)
	}
	pending, err := e.cm.GetConfig(ctx, ctid)
	if err != nil {
		if isContainerGone(err) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("reading pending config of CT %d: %w", ctid, err)
	}
	seen := map[string]bool{}
	for _, v := range append(configManagedVolumes(current), configManagedVolumes(pending)...) {
		if !seen[v] {
			seen[v] = true
			vols = append(vols, v)
		}
	}
	sort.Strings(vols)
	return vols, false, nil
}

// retireContainer stops and destroys the container an install is being rebuilt
// from. It re-reads the live config first and refuses if any managed volume is
// attached, unused or pending, so data the install record does not know about
// is never freed by a rebuild. The job can be cancelled up to the moment the
// first destructive call is made; returns errCancelledBeforeDestroy then.
func (e *Engine) retireContainer(jobCtx context.Context, ctid int, ictx *installContext) error {
	vols, gone, err := e.liveManagedVolumes(jobCtx, ctid)
	if jobCtx.Err() != nil {
		return errCancelledBeforeDestroy
	}
	if err != nil {
		return fmt.Errorf("before destroy: %w", err)
	}
	if gone {
		ictx.warn("Old container %d no longer exists", ctid)
		return nil
	}
	if len(vols) > 0 {
		return &ErrRefused{Reason: fmt.Sprintf(
			"CT %d has managed volume(s) %s that would be deleted with it; refusing to destroy it",
			ctid, strings.Join(vols, ", "))}
	}

	// Last cancellation point. From here on the destroy runs to completion.
	if jobCtx.Err() != nil {
		return errCancelledBeforeDestroy
	}
	ctx := context.WithoutCancel(jobCtx)
	ictx.info("Stopping and destroying old container CT %d...", ctid)
	if err := e.cm.Shutdown(ctx, ctid, 30); err != nil {
		_ = e.cm.Stop(ctx, ctid)
	}
	if err := e.destroyWithRetry(ctx, ctid, ictx.warn); err != nil {
		return fmt.Errorf("destroy old container %d: %w", ctid, err)
	}
	ictx.info("Old container %d destroyed", ctid)
	retrySleep(3 * time.Second) // let storage cleanup settle before re-creating
	return nil
}

// destroyOwnedCT removes the container this job created, and only that one. A
// container the job merely allocated an ID for, or one whose creation was never
// confirmed, is reported and left alone.
func (e *Engine) destroyOwnedCT(ictx *installContext) {
	ct := ictx.job.CreatedCTID
	if ictx.keepCreated != "" {
		if ct > 0 {
			ictx.warn("Not destroying CT %d: %s", ct, ictx.keepCreated)
		}
		return
	}
	if ct <= 0 {
		if ictx.job.CTID > 0 {
			ictx.warn("Not destroying CT %d: this job never confirmed creating it. Check it by hand if it exists.", ictx.job.CTID)
		}
		return
	}
	ictx.info("Cleaning up container %d created by this job...", ct)
	ctx := context.Background()
	_ = e.cm.Stop(ctx, ct)
	if err := e.destroyWithRetry(ctx, ct, ictx.warn); err != nil {
		ictx.warn("Failed to destroy container %d: %v", ct, err)
		return
	}
	ictx.info("Container %d destroyed", ct)
}

// recordCreated marks ctid as created by this job and persists that before
// anything else can fail, so cleanup and restart recovery know they own it.
func (ictx *installContext) recordCreated(ctid int) error {
	ictx.job.CreatedCTID = ctid
	ictx.job.UpdatedAt = time.Now()
	if err := ictx.engine.store.UpdateJob(ictx.job); err != nil {
		return fmt.Errorf("recording created container %d: %w", ctid, err)
	}
	// A rebuild records the replacement with its root disk at once: that is
	// what later proves which container it is.
	if j := ictx.journal; ictx.buildBeside && j != nil {
		j.NewCTID = ctid
		if g, err := ictx.engine.rootGUID(context.WithoutCancel(ictx.ctx), ctid); err != nil {
			ictx.warn("Could not identify the root disk of CT %d: %v", ctid, err)
		} else {
			j.NewRootGUID = g
		}
		if err := ictx.engine.store.PutRebuildJournal(j); err != nil {
			return fmt.Errorf("recording created container %d in the rebuild journal: %w", ctid, err)
		}
	}
	return nil
}

// finish moves a job to a terminal state and persists it. While holdFinish
// is set (a build-beside rebuild that still has to roll back or stop for a
// human) it only records the outcome; finishHeld then makes it terminal.
func (ictx *installContext) finish(state, errMsg string) {
	if ictx.holdFinish {
		ictx.heldState = state
		ictx.job.Error = errMsg
		ictx.job.UpdatedAt = time.Now()
		if err := ictx.engine.store.UpdateJob(ictx.job); err != nil {
			fmt.Printf("  engine:  error: saving job %s: %v\n", ictx.job.ID, err)
		}
		return
	}
	ictx.job.State = state
	ictx.job.Error = errMsg
	now := time.Now()
	ictx.job.UpdatedAt = now
	ictx.job.CompletedAt = &now
	if err := ictx.engine.store.UpdateJob(ictx.job); err != nil {
		fmt.Printf("  engine:  error: saving job %s as %s: %v\n", ictx.job.ID, state, err)
	}
}

// launch runs fn for job in the background with a cancellable context that
// CancelJob can reach, and calls release (the job's reservations) once fn has
// returned, i.e. after the result has been persisted.
func (e *Engine) launch(job *Job, release func(), fn func(ctx context.Context)) {
	ctx, cancel := context.WithCancel(context.Background())
	e.mu.Lock()
	e.cancels[job.ID] = cancel
	e.mu.Unlock()
	go func() {
		defer func() {
			e.mu.Lock()
			delete(e.cancels, job.ID)
			e.mu.Unlock()
			cancel()
			if release != nil {
				release()
			}
		}()
		fn(ctx)
	}()
}

// runPipeline runs steps in order with cancellation checks between them. It
// returns true on success. On failure or cancellation it has already marked the
// job failed/cancelled and destroyed the container this job created (if any).
func (e *Engine) runPipeline(ictx *installContext, steps []pipelineStep) bool {
	releaseCTIDLock := func() {
		if ictx.ctidLocked {
			e.ctidMu.Unlock()
			ictx.ctidLocked = false
		}
	}
	for _, step := range steps {
		if ictx.ctx.Err() != nil {
			releaseCTIDLock()
			ictx.warn("Job cancelled by user")
			e.cleanupCancelledJob(ictx)
			return false
		}
		ictx.transition(step.state)
		if err := step.fn(ictx); err != nil {
			releaseCTIDLock()
			if ictx.ctx.Err() != nil {
				ictx.warn("Job cancelled by user during %s", step.state)
				e.cleanupCancelledJob(ictx)
				return false
			}
			ictx.log("error", "Failed at %s: %v", step.state, err)
			ictx.finish(StateFailed, fmt.Sprintf("%s: %v", step.state, err))
			e.destroyOwnedCT(ictx)
			return false
		}
	}
	return true
}

// preflightSteps are the install steps with no side effects on Proxmox. Rebuilds
// run them before touching the old container.
var preflightSteps = installSteps[:3]

// mergeDevices returns saved followed by any added device whose path is not
// already present, so a rebuild keeps user-configured devices.
func mergeDevices(saved, added []DevicePassthrough) []DevicePassthrough {
	out := append([]DevicePassthrough(nil), saved...)
	seen := make(map[string]bool, len(out))
	for _, d := range out {
		seen[d.Path] = true
	}
	for _, d := range added {
		if !seen[d.Path] {
			seen[d.Path] = true
			out = append(out, d)
		}
	}
	return out
}
