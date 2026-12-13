package engine

// Build-beside rebuilds (Update and Edit of an install).
//
// The replacement container is created next to the old one, stopped and with
// onboot=0 and without the install's managed volumes. The old container is
// then fenced (onboot cleared, shut down) and each managed volume is
// reassigned to the replacement with PVE move_volume, which renames the
// volume for its new owner. Only then is the replacement started and
// provisioned. The old container is destroyed after the result is committed,
// and only once it is proven to hold none of the preserved volumes.
//
// Every step that changes Proxmox state is preceded by a journal write
// (rebuild_journal), so a failure or a restart can find where every volume
// is, by its ZFS guid, and either move it back or stop for a human.
//
// The write boundary: before the replacement is first started, and before
// the appstore re-owns writable bind mounts for it, nothing the old software
// uses has been written, so a failure moves the volumes back, destroys the
// replacement and restarts the old container. After that boundary the old
// software is never restarted automatically: both containers are left
// stopped and the install is marked as error, with the journal saying where
// every volume is.
//
// Anything ambiguous (a lost reply to a move request, a task whose state is
// unknown, a volume found in neither container or more than once) also stops
// for a human. Nothing is destroyed on a guess.

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/battlewithbytes/pve-appstore/internal/catalog"
)

// Journal phases.
const (
	bbPhasePrepared       = "prepared"         // preflight passed; nothing changed yet
	bbPhaseCreated        = "created"          // replacement exists: stopped, onboot=0, no managed volumes
	bbPhaseFencing        = "fencing"          // old container's onboot/running state recorded; being stopped
	bbPhaseMoving         = "moving"           // volumes are being moved to the replacement
	bbPhaseStarting       = "starting"         // replacement started; it shares no writable data with the old one
	bbPhaseWritten        = "may_have_written" // replacement started or bind mounts re-owned, with shared writable data
	bbPhaseCompensating   = "compensating"     // rolling back
	bbPhaseRestoring      = "restoring"        // rolled back and recorded; old container's onboot and running state being restored
	bbPhaseRetirePending  = "retire_pending"   // committed; old container awaits removal
	bbPhaseNeedsAttention = "needs_attention"  // stopped for a human
	bbPhaseDone           = "done"
)

// Volume locations in the journal.
const (
	volAtOld   = "old"
	volToNew   = "to_new" // a move to the replacement was (about to be) requested
	volAtNew   = "new"
	volToOld   = "to_old" // a move back was (about to be) requested
	volUnknown = "unknown"
)

// rebuildJournal is the durable record of one build-beside rebuild.
type rebuildJournal struct {
	JobID     string `json:"job_id"`
	InstallID string `json:"install_id"`
	Phase     string `json:"phase"`
	OldCTID   int    `json:"old_ctid"`
	// NewCTID is the replacement, set once this job has confirmed creating it.
	NewCTID   int    `json:"new_ctid,omitempty"`
	OldHWAddr string `json:"old_hwaddr,omitempty"`
	// Fence state of the old container, recorded before it is changed.
	FenceRecorded    bool `json:"fence_recorded,omitempty"`
	OldOnBoot        bool `json:"old_onboot,omitempty"`
	OldWasRunning    bool `json:"old_was_running,omitempty"`
	OldOnBootCleared bool `json:"old_onboot_cleared,omitempty"`
	// MayHaveWritten is set before the replacement is first started or the
	// appstore re-owns its bind mounts. After it the old software must not be
	// restarted automatically.
	MayHaveWritten bool            `json:"may_have_written,omitempty"`
	Volumes        []journalVolume `json:"volumes,omitempty"`
	Note           string          `json:"note,omitempty"`

	// Container identity: the ZFS guid of each container's root disk. A CT
	// ID, MAC or tag can be reused or copied (a restore keeps them); a root
	// dataset is new for every container. Nothing is stopped, started,
	// changed or destroyed by recovery or cleanup without it.
	CandidateCTID int    `json:"candidate_ctid,omitempty"` // allocated; a create may have been sent
	OldRootGUID   string `json:"old_root_guid,omitempty"`
	NewRootGUID   string `json:"new_root_guid,omitempty"`

	// Committed but the replacement's start-at-boot not yet applied. The
	// setting applied is the install's at that time.
	ActivatePending bool `json:"activate_pending,omitempty"`
}

// journalVolume tracks one preserved managed volume.
type journalVolume struct {
	Name         string `json:"name"`
	OldKey       string `json:"old_key"` // mpN in the old container
	NewKey       string `json:"new_key"` // mpN in the replacement
	Storage      string `json:"storage"`
	GUID         string `json:"guid"`
	OrigVolumeID string `json:"orig_volume_id"`
	VolumeID     string `json:"volume_id"` // last confirmed name
	Location     string `json:"location"`
	UPID         string `json:"upid,omitempty"` // task of the move in progress
}

// describe says where every volume is, for logs and errors.
func (j *rebuildJournal) describe() string {
	var parts []string
	for _, v := range j.Volumes {
		where := v.Location
		switch v.Location {
		case volAtOld:
			where = fmt.Sprintf("in CT %d as %s", j.OldCTID, v.OldKey)
		case volAtNew:
			where = fmt.Sprintf("in CT %d as %s", j.NewCTID, v.NewKey)
		case volToNew, volToOld, volUnknown:
			where = "location unconfirmed (" + v.Location + ")"
		}
		task := ""
		if v.UPID != "" {
			task = ", task " + v.UPID
		}
		parts = append(parts, fmt.Sprintf("%s: %s, last seen as %s, ZFS guid %s%s", v.Name, where, v.VolumeID, v.GUID, task))
	}
	if len(parts) == 0 {
		return "no managed volumes"
	}
	return strings.Join(parts, "; ")
}

func (j *rebuildJournal) guids() map[string]bool {
	m := make(map[string]bool, len(j.Volumes))
	for _, v := range j.Volumes {
		m[v.GUID] = true
	}
	return m
}

// bbLog is how build-beside code reports progress, during a job or during
// restart recovery.
type bbLog func(level, format string, args ...interface{})

func ictxLog(ictx *installContext) bbLog {
	return func(level, format string, args ...interface{}) { ictx.log(level, format, args...) }
}

// buildBesideCreateSteps create and configure the replacement without
// starting it. buildBesideRunSteps start and provision it.
var (
	buildBesideCreateSteps = []pipelineStep{
		{StateAllocateCTID, stepAllocateCTID},
		{StateCreateContainer, stepCreateContainer},
		{StateConfigureContainer, stepConfigureContainer},
	}
	buildBesideRunSteps = installSteps[7:]
)

// openJournalFor returns the install's unfinished journal, if any.
func (e *Engine) openJournalFor(installID string) (*rebuildJournal, error) {
	open, err := e.store.OpenRebuildJournals()
	if err != nil {
		return nil, err
	}
	for _, j := range open {
		if j.InstallID == installID {
			return j, nil
		}
	}
	return nil, nil
}

// refuseIfRebuildUnfinished refuses an operation on an install whose earlier
// rebuild stopped for a human or is still running. A rolled-back rebuild
// whose old container is not yet restored is settled first, so the
// operation acts on a proven container and its settings win over the
// restore's. Callers hold the install's reservation.
func (e *Engine) refuseIfRebuildUnfinished(op, installID string) error {
	j, err := e.openJournalFor(installID)
	if err != nil {
		return fmt.Errorf("checking for an unfinished rebuild: %w", err)
	}
	// After a commit the data is settled; what remains (removing the old
	// container) is retried and acts only on a proven container.
	if j == nil || j.Phase == bbPhaseRetirePending {
		return nil
	}
	if j.Phase == bbPhaseRestoring {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if err := e.settleRestore(ctx, j, e.journalLog(j.JobID)); err != nil {
			return &ErrRefused{Reason: fmt.Sprintf("cannot %s: CT %d could not be restored after an earlier rebuild (job %s) was rolled back: %v",
				op, j.OldCTID, j.JobID, err)}
		}
		return nil
	}
	return &ErrRefused{Reason: fmt.Sprintf("cannot %s: an earlier rebuild (job %s) is unfinished (%s). %s",
		op, j.JobID, j.Phase, j.describe())}
}

// runBuildBeside replaces inst's container with a new one built from job,
// moving its managed volumes across. See the top of this file.
func (e *Engine) runBuildBeside(bg context.Context, job *Job, inst *Install, app *catalog.AppManifest, what string) {
	ictx := &installContext{ctx: bg, engine: e, job: job, manifest: app, buildBeside: true,
		// The generic failure and cancel cleanup destroys by CT ID; a rebuild
		// removes its replacement itself, after proving which container it is.
		keepCreated: "the rebuild removes its replacement itself"}
	lg := ictxLog(ictx)
	ictx.info("Starting %s. The current container CT %d is kept until the replacement works.", what, inst.CTID)
	e.preserveHWAddr(ictx, inst)

	// 1. Checks with no side effects.
	if !e.runPipeline(ictx, preflightSteps) {
		ictx.info("The existing container CT %d was not touched", inst.CTID)
		return
	}
	j, err := e.buildBesidePreflight(bg, inst, job, app, lg)
	if err != nil {
		ictx.log("error", "%v", err)
		ictx.finish(StateFailed, err.Error())
		ictx.info("The existing container CT %d was not touched", inst.CTID)
		return
	}
	if bg.Err() != nil {
		ictx.finish(StateCancelled, "cancelled by user")
		ictx.info("Cancelled before anything was changed")
		return
	}
	j.JobID = job.ID
	if err := e.store.PutRebuildJournal(j); err != nil {
		ictx.log("error", "Could not save the rebuild journal: %v", err)
		ictx.finish(StateFailed, fmt.Sprintf("saving rebuild journal: %v", err))
		return
	}
	ictx.journal = j

	// 2. Create the replacement: stopped, onboot=0, no managed volumes.
	// recordCreated puts it and its root disk in the journal. A failure, or
	// a cancel, goes through the same rollback as later ones.
	ictx.holdFinish = true
	created := e.runPipeline(ictx, buildBesideCreateSteps)
	ictx.holdFinish = false
	if !created {
		state := StateFailed
		if bg.Err() != nil || ictx.heldState == StateCancelled {
			state = StateCancelled
		}
		if job.CreatedCTID > 0 {
			e.failBeforeWrite(ictx, job.Error, state)
			return
		}
		if j.CandidateCTID > 0 {
			if _, err := e.cm.Status(context.WithoutCancel(bg), j.CandidateCTID); !isContainerGone(err) {
				lg("warn", "CT %d may have been created for this rebuild, but that was never confirmed, so it is not removed automatically. Check it by hand.", j.CandidateCTID)
			}
		}
		j.Phase = bbPhaseDone
		j.Note = "the replacement was not created; the old container was not touched"
		e.saveJournal(j, lg)
		ictx.finish(state, job.Error)
		ictx.info("The existing container CT %d was not touched", inst.CTID)
		return
	}
	j.Phase = bbPhaseCreated
	if j.NewRootGUID == "" {
		e.failBeforeWrite(ictx, fmt.Sprintf("the root disk of the new container CT %d could not be identified", j.NewCTID), StateFailed)
		return
	}
	if err := e.store.PutRebuildJournal(j); err != nil {
		e.failBeforeWrite(ictx, fmt.Sprintf("saving rebuild journal: %v", err), StateFailed)
		return
	}
	if bg.Err() != nil {
		e.failBeforeWrite(ictx, "cancelled by user", StateCancelled)
		return
	}

	// From here on the operations are not cancellable mid-step; cancellation
	// is checked between them.
	ctx := context.WithoutCancel(bg)

	// 3. Fence the old container.
	if err := e.fenceOld(ctx, j, lg); err != nil {
		e.failBeforeWrite(ictx, err.Error(), StateFailed)
		return
	}
	if bg.Err() != nil {
		e.failBeforeWrite(ictx, "cancelled by user", StateCancelled)
		return
	}

	// 4. Move each managed volume to the replacement.
	j.Phase = bbPhaseMoving
	if err := e.store.PutRebuildJournal(j); err != nil {
		e.failBeforeWrite(ictx, fmt.Sprintf("saving rebuild journal: %v", err), StateFailed)
		return
	}
	for i := range j.Volumes {
		if err := e.moveOne(ctx, j, i, volAtNew, lg); err != nil {
			e.failBeforeWrite(ictx, err.Error(), StateFailed)
			return
		}
		if bg.Err() != nil {
			e.failBeforeWrite(ictx, "cancelled by user", StateCancelled)
			return
		}
	}
	for _, v := range j.Volumes {
		for k := range job.MountPoints {
			if job.MountPoints[k].Type == "volume" && job.MountPoints[k].Name == v.Name {
				job.MountPoints[k].VolumeID = v.VolumeID
			}
		}
	}

	// 5. The write boundary. Record it before anything can write. A
	// replacement with no data volumes and no writable bind mounts shares
	// nothing writable with the old container, so it can still be rolled back.
	shared := len(j.Volumes) > 0 || hasWritableBind(job.MountPoints)
	j.MayHaveWritten = shared
	j.Phase = bbPhaseStarting
	if shared {
		j.Phase = bbPhaseWritten
	}
	if err := e.store.PutRebuildJournal(j); err != nil {
		e.failBeforeWrite(ictx, fmt.Sprintf("saving rebuild journal: %v", err), StateFailed)
		return
	}
	job.UpdatedAt = time.Now()
	if err := e.store.UpdateJob(job); err != nil {
		lg("warn", "Could not save the job's new volume IDs: %v", err)
	}
	fail := func(cause string) {
		if shared {
			e.failAfterWrite(ictx, cause)
			return
		}
		state := StateFailed
		if bg.Err() != nil || ictx.heldState == StateCancelled {
			state = StateCancelled
		}
		e.failBeforeWrite(ictx, cause, state)
	}
	if shared {
		// The replacement now holds or can change the install's data.
		ictx.keepCreated = "it holds or may have changed this install's data"
	}
	if err := e.reownBindMounts(ictx); err != nil {
		fail(err.Error())
		return
	}
	ictx.holdFinish = true
	ok := e.runPipeline(ictx, buildBesideRunSteps)
	ictx.holdFinish = false
	if !ok {
		fail(ictx.job.Error)
		return
	}

	// 6. The commit boundary. A cancel accepted before it is honoured; after
	// it the job is no longer cancellable (CancelJob cancels under e.mu).
	e.mu.Lock()
	delete(e.cancels, job.ID)
	cancelled := bg.Err() != nil
	e.mu.Unlock()
	if cancelled || ictx.heldState == StateCancelled {
		ictx.heldState = StateCancelled
		fail("cancelled by user")
		return
	}

	// 7. Commit, then activate the replacement and retire the old container.
	e.commitBuildBeside(ictx, inst, app)
	if job.State != StateCompleted {
		return
	}
	if err := e.retireOld(ctx, j, lg); err != nil {
		lg("warn", "The update is done, but the old container CT %d was not removed: %v. It will be retried.", j.OldCTID, err)
	} else {
		lg("info", "Old container CT %d removed", j.OldCTID)
	}
	ictx.info("Done: %s (CT %d).", what, job.CTID)
}

// preserveHWAddr keeps the install's MAC so DHCP hands the replacement the
// same IP: the stored one, or else the old container's.
func (e *Engine) preserveHWAddr(ictx *installContext, inst *Install) {
	if inst.MACAddress != "" {
		ictx.hwAddr = inst.MACAddress
		ictx.info("Using stored MAC address: %s", ictx.hwAddr)
		return
	}
	if inst.CTID <= 0 {
		return
	}
	cfg, err := e.cm.GetConfig(ictx.ctx, inst.CTID)
	if err != nil {
		ictx.warn("Could not read container config for MAC address: %v", err)
		return
	}
	if net0, ok := cfg["net0"].(string); ok {
		ictx.hwAddr = extractHWAddr(net0)
		if ictx.hwAddr != "" {
			ictx.info("Preserved MAC address from container: %s", ictx.hwAddr)
		}
	}
}

func (e *Engine) saveJournal(j *rebuildJournal, lg bbLog) {
	if err := e.store.PutRebuildJournal(j); err != nil {
		lg("error", "Could not save the rebuild journal (phase %s): %v. Where the volumes are: %s", j.Phase, err, j.describe())
	}
}

// buildBesidePreflight checks everything that can be checked without
// changing anything and returns the journal for the rebuild. Each managed
// volume must be attached to the old container exactly as recorded, on ZFS,
// with no pending change, and the new version must keep the same volume
// layout, because move_volume carries the mount options across unchanged.
func (e *Engine) buildBesidePreflight(ctx context.Context, inst *Install, job *Job, app *catalog.AppManifest, lg bbLog) (*rebuildJournal, error) {
	refuse := func(format string, args ...interface{}) error {
		return &ErrRefused{Reason: fmt.Sprintf(format, args...)}
	}
	old := inst.CTID
	if old <= 0 {
		return nil, refuse("install %s has no container to rebuild from", inst.ID)
	}

	// An earlier rebuild of this install must be finished. One that only
	// awaits removal of its old container is settled first.
	if prev, err := e.openJournalFor(inst.ID); err != nil {
		return nil, fmt.Errorf("checking for an unfinished rebuild: %w", err)
	} else if prev != nil {
		switch prev.Phase {
		case bbPhaseRetirePending:
			if err := e.retireOld(ctx, prev, lg); err != nil {
				return nil, refuse("the container CT %d left by an earlier rebuild could not be removed first: %v", prev.OldCTID, err)
			}
		case bbPhaseRestoring:
			if err := e.settleRestore(ctx, prev, lg); err != nil {
				return nil, refuse("CT %d could not be restored after an earlier rebuild was rolled back: %v", prev.OldCTID, err)
			}
		default:
			return nil, refuse("an earlier rebuild (job %s) is unfinished (%s). %s", prev.JobID, prev.Phase, prev.describe())
		}
	}

	if _, err := e.cm.Status(ctx, old); err != nil {
		return nil, fmt.Errorf("reading CT %d: %w", old, err)
	}
	if ha, err := e.cm.IsHAManaged(ctx, old); err != nil {
		return nil, refuse("cannot tell whether CT %d is managed by HA (%v); refusing", old, err)
	} else if ha {
		return nil, refuse("CT %d is managed by HA, which could start it during the rebuild; remove it from HA first", old)
	}
	if snaps, err := e.cm.ListSnapshots(ctx, old); err != nil {
		return nil, refuse("cannot list the snapshots of CT %d (%v); refusing", old, err)
	} else if len(snaps) > 0 {
		return nil, refuse("CT %d has snapshots (%s); volumes used by snapshots cannot be moved, so remove them first", old, strings.Join(snaps, ", "))
	}

	current, err := e.cm.GetConfigCurrent(ctx, old)
	if err != nil {
		return nil, fmt.Errorf("reading CT %d config: %w", old, err)
	}
	withPending, err := e.cm.GetConfig(ctx, old)
	if err != nil {
		return nil, fmt.Errorf("reading CT %d pending config: %w", old, err)
	}
	if lock, _ := current["lock"].(string); lock != "" {
		return nil, refuse("CT %d is locked (%s)", old, lock)
	}
	if isTrue(current["template"]) {
		return nil, refuse("CT %d is a template", old)
	}
	if liveUnpriv := isTrue(current["unprivileged"]); liveUnpriv != job.Unprivileged || inst.Unprivileged != job.Unprivileged {
		return nil, refuse("the rebuild would change whether the container is unprivileged, which changes file ownership on its volumes")
	}
	if !sameStrings(idmapLines(current), manifestIdmap(app)) {
		return nil, refuse("CT %d's UID/GID mapping differs from what the new version would create", old)
	}

	// Recorded managed volumes, by key.
	recorded := map[string]MountPoint{}
	for _, mp := range inst.MountPoints {
		if mp.Type == "volume" {
			recorded[fmt.Sprintf("mp%d", mp.Index)] = mp
		}
	}
	// The live config must hold exactly those, unchanged and with nothing pending.
	for k, v := range current {
		if !volumeKeyRe.MatchString(k) {
			continue
		}
		s, _ := v.(string)
		vol := strings.SplitN(s, ",", 2)[0]
		if vol == "" || strings.HasPrefix(vol, "/") {
			continue
		}
		mp, ok := recorded[k]
		if !ok {
			return nil, refuse("CT %d has a volume the install does not record (%s: %s); refusing so it is not lost", old, k, vol)
		}
		if vol != mp.VolumeID {
			return nil, refuse("CT %d %s is %s, but the install records %s", old, k, vol, mp.VolumeID)
		}
	}
	for k, mp := range recorded {
		cur, _ := current[k].(string)
		pend, _ := withPending[k].(string)
		if strings.SplitN(cur, ",", 2)[0] != mp.VolumeID {
			return nil, refuse("volume %s (%s) is not attached to CT %d as %s", mp.Name, mp.VolumeID, old, k)
		}
		if pend != cur {
			return nil, refuse("CT %d has a pending change to %s; apply or revert it first", old, k)
		}
		// move_volume carries the live mount options across, so they must be
		// what the install records.
		opts := mountOptions(cur)
		if opts["mp"] != mp.MountPath {
			return nil, refuse("CT %d mounts volume %s at %q, but the install records %q", old, mp.Name, opts["mp"], mp.MountPath)
		}
		if ro := isTrue(opts["ro"]); ro != mp.ReadOnly {
			return nil, refuse("CT %d mounts volume %s %s, but the install records it %s", old, mp.Name, access(ro), access(mp.ReadOnly))
		}
	}
	for k, v := range withPending {
		if !volumeKeyRe.MatchString(k) || current[k] != nil {
			continue
		}
		if s, _ := v.(string); !strings.HasPrefix(s, "/") {
			return nil, refuse("CT %d has a pending volume %s; apply or revert it first", old, k)
		}
	}

	// The new version must keep the same managed volume layout.
	jobVols := map[string]MountPoint{}
	for _, mp := range job.MountPoints {
		if mp.Type == "volume" {
			jobVols[mp.Name] = mp
		}
	}
	if len(jobVols) != len(recorded) {
		return nil, refuse("the rebuild would change the number of data volumes")
	}
	for _, mp := range recorded {
		jm, ok := jobVols[mp.Name]
		if !ok || jm.Index != mp.Index || jm.MountPath != mp.MountPath || jm.ReadOnly != mp.ReadOnly ||
			jm.Storage != mp.Storage || jm.VolumeID != mp.VolumeID {
			return nil, refuse("the rebuild would change data volume %s", mp.Name)
		}
	}
	if err := sameVolumeLayout(inst.MountPoints, app); err != nil {
		return nil, refuse("version %s %v; a rebuild carries the data volumes across unchanged, so it cannot do that yet", app.Version, err)
	}

	j := &rebuildJournal{InstallID: inst.ID, Phase: bbPhasePrepared, OldCTID: old}
	if net0, ok := current["net0"].(string); ok {
		j.OldHWAddr = extractHWAddr(net0)
	}
	if j.OldRootGUID, err = e.rootGUID(ctx, old); err != nil {
		return nil, fmt.Errorf("identifying the root disk of CT %d: %w", old, err)
	}
	if j.OldRootGUID == "" {
		return nil, refuse("CT %d's root disk is not on ZFS storage; a rebuild identifies containers by their ZFS root disk", old)
	}
	if si, err := e.cm.GetStorageInfo(ctx, job.Storage); err != nil {
		return nil, fmt.Errorf("reading storage %s: %w", job.Storage, err)
	} else if si.Type != "zfspool" {
		return nil, refuse("storage %s is %s; a rebuild needs the new container's root disk on ZFS storage", job.Storage, si.Type)
	}
	keys := make([]string, 0, len(recorded))
	for k := range recorded {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	seen := map[string]bool{}
	for _, k := range keys {
		mp := recorded[k]
		id, err := e.cm.VolumeIdentity(ctx, mp.VolumeID)
		if errors.Is(err, ErrNoVolumeIdentity) {
			return nil, refuse("volume %s (%s) is not on ZFS storage; only ZFS volumes can be carried across a rebuild", mp.Name, mp.VolumeID)
		}
		if err != nil {
			return nil, fmt.Errorf("identifying volume %s (%s): %w", mp.Name, mp.VolumeID, err)
		}
		if seen[id.GUID] {
			return nil, refuse("two volumes share ZFS guid %s", id.GUID)
		}
		seen[id.GUID] = true
		j.Volumes = append(j.Volumes, journalVolume{
			Name: mp.Name, OldKey: k, NewKey: k, Storage: id.Storage, GUID: id.GUID,
			OrigVolumeID: mp.VolumeID, VolumeID: mp.VolumeID, Location: volAtOld,
		})
	}
	return j, nil
}

func isTrue(v interface{}) bool {
	switch t := v.(type) {
	case string:
		return t == "1"
	case float64:
		return t == 1
	case int:
		return t == 1
	case bool:
		return t
	}
	return false
}

// idmapLines returns a config's lxc.idmap entries, sorted.
func idmapLines(cfg map[string]interface{}) []string {
	var out []string
	raw, _ := cfg["lxc"].([]interface{})
	for _, item := range raw {
		pair, _ := item.([]interface{})
		if len(pair) == 2 {
			if k, _ := pair[0].(string); k == "lxc.idmap" {
				v, _ := pair[1].(string)
				out = append(out, strings.Join(strings.Fields(v), " "))
			}
		}
	}
	sort.Strings(out)
	return out
}

// manifestIdmap returns the lxc.idmap entries a manifest adds, sorted.
func manifestIdmap(app *catalog.AppManifest) []string {
	var out []string
	for _, line := range app.LXC.ExtraConfig {
		k, v, ok := strings.Cut(line, ":")
		if ok && strings.TrimSpace(k) == "lxc.idmap" {
			out = append(out, strings.Join(strings.Fields(v), " "))
		}
	}
	sort.Strings(out)
	return out
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// fenceOld records the old container's onboot and running state, clears
// onboot and stops it, so it cannot run alongside the replacement.
func (e *Engine) fenceOld(ctx context.Context, j *rebuildJournal, lg bbLog) error {
	if err := e.proveCT(ctx, j.OldCTID, j.OldRootGUID); err != nil {
		return err
	}
	cfg, err := e.cm.GetConfigCurrent(ctx, j.OldCTID)
	if err != nil {
		return fmt.Errorf("reading CT %d before stopping it: %w", j.OldCTID, err)
	}
	status, err := e.cm.Status(ctx, j.OldCTID)
	if err != nil {
		return fmt.Errorf("reading CT %d status: %w", j.OldCTID, err)
	}
	j.FenceRecorded = true
	j.OldOnBoot = isTrue(cfg["onboot"])
	j.OldWasRunning = status == "running"
	j.Phase = bbPhaseFencing
	if err := e.store.PutRebuildJournal(j); err != nil {
		return fmt.Errorf("saving rebuild journal: %w", err)
	}
	if j.OldOnBoot {
		if err := e.cm.UpdateConfig(ctx, j.OldCTID, url.Values{"onboot": {"0"}}); err != nil {
			return fmt.Errorf("turning off start-at-boot for CT %d: %w", j.OldCTID, err)
		}
		j.OldOnBootCleared = true
		if err := e.store.PutRebuildJournal(j); err != nil {
			return fmt.Errorf("saving rebuild journal: %w", err)
		}
	}
	if j.OldWasRunning {
		lg("info", "Stopping the old container CT %d...", j.OldCTID)
		if err := e.cm.Shutdown(ctx, j.OldCTID, 60); err != nil {
			lg("warn", "Clean shutdown of CT %d failed (%v); stopping it", j.OldCTID, err)
			if err := e.cm.Stop(ctx, j.OldCTID); err != nil {
				return fmt.Errorf("stopping CT %d: %w", j.OldCTID, err)
			}
		}
	}
	return e.requireStopped(ctx, j.OldCTID)
}

func (e *Engine) requireStopped(ctx context.Context, ctid int) error {
	status, err := e.cm.Status(ctx, ctid)
	if err != nil {
		return fmt.Errorf("reading CT %d status: %w", ctid, err)
	}
	if status != "stopped" {
		return fmt.Errorf("CT %d is %s, not stopped", ctid, status)
	}
	return nil
}

// errAmbiguous marks a state that only a human should resolve.
var errAmbiguous = errors.New("needs a human")

// moveOne moves volume i of j to "to" (volAtNew or volAtOld) and verifies
// it arrived. The journal is saved before the request and again with its
// task ID, so a restart knows a move may be under way. An error wrapping
// errAmbiguous means the volume's location is not known.
func (e *Engine) moveOne(ctx context.Context, j *rebuildJournal, i int, to string, lg bbLog) error {
	v := &j.Volumes[i]
	fromCT, fromKey, toCT, toKey, pending := j.OldCTID, v.OldKey, j.NewCTID, v.NewKey, volToNew
	if to == volAtOld {
		fromCT, fromKey, toCT, toKey, pending = j.NewCTID, v.NewKey, j.OldCTID, v.OldKey, volToOld
	}
	// Both containers stopped, the volume where expected, the target key free.
	for _, ct := range []int{fromCT, toCT} {
		if err := e.requireStopped(ctx, ct); err != nil {
			return err
		}
	}
	src, err := e.cm.GetConfigCurrent(ctx, fromCT)
	if err != nil {
		return fmt.Errorf("reading CT %d config: %w", fromCT, err)
	}
	dst, err := e.cm.GetConfigCurrent(ctx, toCT)
	if err != nil {
		return fmt.Errorf("reading CT %d config: %w", toCT, err)
	}
	dstPending, err := e.cm.GetConfig(ctx, toCT)
	if err != nil {
		return fmt.Errorf("reading CT %d pending config: %w", toCT, err)
	}
	entry, _ := src[fromKey].(string)
	vol := strings.SplitN(entry, ",", 2)[0]
	if vol == "" {
		return fmt.Errorf("volume %s is not attached to CT %d as %s", v.Name, fromCT, fromKey)
	}
	id, err := e.cm.VolumeIdentity(ctx, vol)
	if err != nil {
		return fmt.Errorf("identifying %s before moving it: %w", vol, err)
	}
	if id.GUID != v.GUID {
		return fmt.Errorf("CT %d %s is %s with ZFS guid %s, not volume %s (guid %s)", fromCT, fromKey, vol, id.GUID, v.Name, v.GUID)
	}
	if dst[toKey] != nil || dstPending[toKey] != nil {
		return fmt.Errorf("CT %d already has %s", toCT, toKey)
	}
	fromDigest, _ := src["digest"].(string)
	toDigest, _ := dst["digest"].(string)

	v.VolumeID = vol
	v.Location = pending
	v.UPID = ""
	if err := e.store.PutRebuildJournal(j); err != nil {
		v.Location = volAtOld
		if to == volAtOld {
			v.Location = volAtNew
		}
		return fmt.Errorf("saving rebuild journal: %w", err)
	}
	lg("info", "Moving volume %s from CT %d (%s) to CT %d (%s)...", v.Name, fromCT, fromKey, toCT, toKey)
	upid, err := e.cm.StartMoveVolume(ctx, VolumeMove{FromCTID: fromCT, FromKey: fromKey, ToCTID: toCT, ToKey: toKey,
		FromDigest: fromDigest, ToDigest: toDigest})
	if err != nil {
		if errors.Is(err, ErrTaskNotStarted) {
			// PVE refused before starting: nothing moved.
			if to == volAtOld {
				v.Location = volAtNew
			} else {
				v.Location = volAtOld
			}
			e.saveJournal(j, lg)
			return fmt.Errorf("moving volume %s: %w", v.Name, err)
		}
		v.Location = volUnknown
		e.saveJournal(j, lg)
		return fmt.Errorf("moving volume %s: the request's outcome is unknown (%v): %w", v.Name, err, errAmbiguous)
	}
	v.UPID = upid
	if err := e.store.PutRebuildJournal(j); err != nil {
		lg("warn", "Could not save the task ID %s of the move: %v", upid, err)
	}
	waitErr := e.cm.WaitTask(ctx, upid)
	if waitErr != nil {
		st, err := e.cm.TaskStatus(ctx, upid)
		if err != nil || st.Running {
			v.Location = volUnknown
			e.saveJournal(j, lg)
			return fmt.Errorf("moving volume %s: task %s did not finish (%v): %w", v.Name, upid, waitErr, errAmbiguous)
		}
		lg("warn", "Moving volume %s failed: %v", v.Name, waitErr)
	}
	// Whatever the task reported, find where the volume is now.
	where, volid, err := e.locateVolume(ctx, j, v)
	if err != nil {
		v.Location = volUnknown
		e.saveJournal(j, lg)
		return fmt.Errorf("after moving volume %s: %v: %w", v.Name, err, errAmbiguous)
	}
	v.Location, v.VolumeID, v.UPID = where, volid, ""
	e.saveJournal(j, lg)
	if where != to {
		return fmt.Errorf("moving volume %s failed; it is still in CT %d: %v", v.Name, fromCT, waitErr)
	}
	lg("info", "Volume %s is now %s in CT %d", v.Name, volid, toCT)
	return nil
}

// locateVolume finds v by its ZFS guid and says which container's applied
// config holds it under its journal key. It fails unless exactly one
// dataset has the guid and exactly one of the two containers references it
// there, with no pending change to that key.
func (e *Engine) locateVolume(ctx context.Context, j *rebuildJournal, v *journalVolume) (where, volid string, err error) {
	found, err := e.cm.FindVolumesByGUID(ctx, v.Storage, v.GUID)
	if err != nil {
		return "", "", fmt.Errorf("searching for ZFS guid %s: %w", v.GUID, err)
	}
	if len(found) != 1 {
		return "", "", fmt.Errorf("found %d datasets with ZFS guid %s", len(found), v.GUID)
	}
	volid = found[0].VolumeID
	refs := 0
	check := func(ct int, key, name string) error {
		if ct <= 0 {
			return nil
		}
		cur, err := e.cm.GetConfigCurrent(ctx, ct)
		if err != nil {
			if isContainerGone(err) {
				return nil
			}
			return fmt.Errorf("reading CT %d config: %w", ct, err)
		}
		pend, err := e.cm.GetConfig(ctx, ct)
		if err != nil {
			return fmt.Errorf("reading CT %d pending config: %w", ct, err)
		}
		for _, cfg := range []map[string]interface{}{cur, pend} {
			for k, val := range cfg {
				s, _ := val.(string)
				if strings.SplitN(s, ",", 2)[0] != volid {
					continue
				}
				if k != key {
					return fmt.Errorf("CT %d references %s as %s, not %s", ct, volid, k, key)
				}
			}
		}
		c, _ := cur[key].(string)
		p, _ := pend[key].(string)
		if strings.SplitN(c, ",", 2)[0] == volid {
			if p != c {
				return fmt.Errorf("CT %d has a pending change to %s", ct, key)
			}
			refs++
			where = name
		} else if strings.SplitN(p, ",", 2)[0] == volid {
			return fmt.Errorf("CT %d has %s only as a pending change to %s", ct, volid, key)
		}
		return nil
	}
	if err := check(j.OldCTID, v.OldKey, volAtOld); err != nil {
		return "", "", err
	}
	if err := check(j.NewCTID, v.NewKey, volAtNew); err != nil {
		return "", "", err
	}
	if refs != 1 {
		return "", "", fmt.Errorf("%s (ZFS guid %s) is attached to %d of CT %d and CT %d", volid, v.GUID, refs, j.OldCTID, j.NewCTID)
	}
	return where, volid, nil
}

// holdsPreserved reports whether ctid's config, applied or pending, refers
// to any volume whose ZFS guid is in guids. A volume that cannot be
// identified counts as held, except one on storage without guids.
func (e *Engine) holdsPreserved(ctx context.Context, ctid int, guids map[string]bool) (bool, error) {
	cur, err := e.cm.GetConfigCurrent(ctx, ctid)
	if err != nil {
		return false, err
	}
	pend, err := e.cm.GetConfig(ctx, ctid)
	if err != nil {
		return false, err
	}
	for _, cfg := range []map[string]interface{}{cur, pend} {
		for k, val := range cfg {
			if k != "rootfs" && !volumeKeyRe.MatchString(k) {
				continue
			}
			s, _ := val.(string)
			vol := strings.SplitN(s, ",", 2)[0]
			if vol == "" || strings.HasPrefix(vol, "/") {
				continue
			}
			id, err := e.cm.VolumeIdentity(ctx, vol)
			if errors.Is(err, ErrNoVolumeIdentity) {
				continue
			}
			if err != nil {
				return true, fmt.Errorf("identifying %s of CT %d: %w", vol, ctid, err)
			}
			if guids[id.GUID] {
				return true, nil
			}
		}
	}
	return false, nil
}

// failBeforeWrite rolls a rebuild back before the write boundary: volumes
// back to the old container, the replacement destroyed, the old container
// restored. If that cannot be done safely both containers are left stopped
// for a human.
func (e *Engine) failBeforeWrite(ictx *installContext, cause, state string) {
	j := ictx.journal
	lg := ictxLog(ictx)
	ictx.keepCreated = "the rebuild is being rolled back"
	lg("error", "The rebuild failed before the new container was started: %s. Rolling back.", cause)
	ctx := context.WithoutCancel(ictx.ctx)
	if err := e.rollBack(ctx, j, lg); err != nil {
		if errors.Is(err, errRestorePending) {
			lg("error", "Rolled back: the data is back in CT %d and the install records it, but %v. "+
				"This is retried at startup and before the next update.", j.OldCTID, err)
			ictx.finish(state, fmt.Sprintf("%s (rolled back; %v)", cause, err))
			return
		}
		e.needsAttention(ctx, j, ictx.job.InstallID, fmt.Sprintf("%s; rollback stopped: %v", cause, err), lg)
		ictx.finish(StateFailed, fmt.Sprintf("%s; rollback stopped for a human: %v", cause, err))
		return
	}
	lg("info", "Rolled back: the install is unchanged and its data is back in CT %d", j.OldCTID)
	ictx.finish(state, cause+" (rolled back)")
}

// failAfterWrite handles a failure after the write boundary: the old
// software is not restarted, both containers are stopped, and the install
// is marked as error with the journal saying where the data is.
func (e *Engine) failAfterWrite(ictx *installContext, cause string) {
	ctx := context.WithoutCancel(ictx.ctx)
	j := ictx.journal
	lg := ictxLog(ictx)
	msg := fmt.Sprintf("the new container CT %d failed after it was started (%s). Its data may have changed, "+
		"so the old version in CT %d is not restarted automatically", j.NewCTID, cause, j.OldCTID)
	e.needsAttention(ctx, j, ictx.job.InstallID, msg, lg)
	state := StateFailed
	if ictx.heldState == StateCancelled {
		state = StateCancelled
	}
	ictx.finish(state, msg)
}

// needsAttention stops the rebuild's containers, marks the install as error
// and leaves the journal for a human. A container is stopped only once it
// is proven to be the rebuild's, and the old one only if it was fenced (an
// unfenced old container never shared data with the replacement).
func (e *Engine) needsAttention(ctx context.Context, j *rebuildJournal, installID, why string, lg bbLog) {
	for _, c := range []struct {
		id   int
		guid string
		stop bool
	}{{j.NewCTID, j.NewRootGUID, true}, {j.OldCTID, j.OldRootGUID, j.FenceRecorded}} {
		if c.id <= 0 || !c.stop {
			continue
		}
		st, err := e.cm.Status(ctx, c.id)
		if err != nil || st != "running" {
			continue
		}
		if err := e.proveCT(ctx, c.id, c.guid); err != nil {
			lg("error", "Not stopping CT %d: %v", c.id, err)
			continue
		}
		if err := e.cm.Stop(ctx, c.id); err != nil {
			lg("error", "Could not stop CT %d: %v", c.id, err)
		}
	}
	j.Phase = bbPhaseNeedsAttention
	j.Note = why
	e.saveJournal(j, lg)
	if inst, err := e.store.GetInstall(installID); err == nil {
		inst.Status = "error"
		if err := e.store.UpdateInstall(inst); err != nil {
			lg("error", "Could not mark install %s as error: %v", installID, err)
		}
	}
	lg("error", "Stopped for a human: %s. Old container CT %d, new container CT %d. Volumes: %s",
		why, j.OldCTID, j.NewCTID, j.describe())
}

// rollBack undoes a rebuild that has not crossed the write boundary. It
// returns an error, having changed nothing further, as soon as anything is
// ambiguous.
func (e *Engine) rollBack(ctx context.Context, j *rebuildJournal, lg bbLog) error {
	if j.MayHaveWritten {
		return errors.New("the new container may have written to the data")
	}
	if j.Phase == bbPhaseRestoring {
		return e.finishRestore(ctx, j, lg)
	}
	// Both containers must be the rebuild's before anything is moved,
	// stopped or destroyed: after a restart either ID may have been reused.
	if err := e.proveCT(ctx, j.OldCTID, j.OldRootGUID); err != nil {
		return fmt.Errorf("the old container: %w", err)
	}
	newExists := false
	if j.NewCTID > 0 {
		if _, err := e.cm.Status(ctx, j.NewCTID); err == nil {
			if err := e.proveCT(ctx, j.NewCTID, j.NewRootGUID); err != nil {
				return fmt.Errorf("the new container: %w", err)
			}
			newExists = true
		} else if !isContainerGone(err) {
			return fmt.Errorf("reading CT %d: %w", j.NewCTID, err)
		}
	}
	j.Phase = bbPhaseCompensating
	if err := e.store.PutRebuildJournal(j); err != nil {
		return fmt.Errorf("saving rebuild journal: %w", err)
	}
	if newExists {
		if st, err := e.cm.Status(ctx, j.NewCTID); err == nil && st != "stopped" {
			if err := e.cm.Stop(ctx, j.NewCTID); err != nil {
				return fmt.Errorf("stopping CT %d: %w", j.NewCTID, err)
			}
		}
	}
	// Bring every volume back, last moved first.
	for i := len(j.Volumes) - 1; i >= 0; i-- {
		v := &j.Volumes[i]
		if v.Location == volToNew || v.Location == volToOld || v.Location == volUnknown {
			if err := e.settleTask(ctx, v, lg); err != nil {
				return err
			}
			where, volid, err := e.locateVolume(ctx, j, v)
			if err != nil {
				return fmt.Errorf("volume %s: %w", v.Name, err)
			}
			v.Location, v.VolumeID, v.UPID = where, volid, ""
			e.saveJournal(j, lg)
		}
		if v.Location == volAtNew {
			if err := e.moveOne(ctx, j, i, volAtOld, lg); err != nil {
				return err
			}
		}
	}
	// The replacement now holds none of the data. Prove that, and that it
	// is this rebuild's replacement, before every destroy attempt.
	if newExists {
		prove := func() error {
			if err := e.proveCT(ctx, j.NewCTID, j.NewRootGUID); err != nil {
				return err
			}
			held, err := e.holdsPreserved(ctx, j.NewCTID, j.guids())
			if err != nil || held {
				return fmt.Errorf("CT %d may still hold preserved data (%v); not destroying it", j.NewCTID, err)
			}
			return nil
		}
		if err := e.destroyProven(ctx, j.NewCTID, prove, lg); err != nil {
			return fmt.Errorf("removing the new container CT %d: %w", j.NewCTID, err)
		}
		lg("info", "Removed the new container CT %d", j.NewCTID)
	}
	// Record the outcome, with the volumes' new names, before restoring the
	// old container, so a restart finishes the restore.
	inst, err := e.rolledBackInstall(j, lg)
	if err != nil {
		return err
	}
	j.Phase = bbPhaseRestoring
	if err := e.store.FinishRollback(j, inst); err != nil {
		return fmt.Errorf("recording the rollback: %w", err)
	}
	return e.finishRestore(ctx, j, lg)
}

// errRestorePending marks a rollback whose data is back and recorded but
// whose old container is not yet restored; the journal stays "restoring"
// and the restore is retried.
var errRestorePending = errors.New("restoring the old container failed")

// finishRestore restores the old container and closes the journal. An
// error wraps errRestorePending (retry later) or errAmbiguous (the
// container or its data is not where it should be: a human decides).
func (e *Engine) finishRestore(ctx context.Context, j *rebuildJournal, lg bbLog) error {
	// Another operation may have settled it meanwhile.
	if cur, err := e.store.GetRebuildJournal(j.JobID); err != nil {
		return fmt.Errorf("%w: reading rebuild journal: %v", errRestorePending, err)
	} else if cur != nil && cur.Phase != bbPhaseRestoring {
		*j = *cur
		return nil
	} else if cur != nil {
		*j = *cur
	}
	if err := e.restoreOld(ctx, j); err != nil {
		if errors.Is(err, errAmbiguous) {
			return err
		}
		return fmt.Errorf("%w: %v", errRestorePending, err)
	}
	j.Phase = bbPhaseDone
	j.Note = "rolled back"
	if err := e.store.PutRebuildJournal(j); err != nil {
		return fmt.Errorf("%w: saving rebuild journal: %v", errRestorePending, err)
	}
	return nil
}

// settleRestore finishes a pending restore; if the container or its data is
// not where it should be, it stops for a human.
func (e *Engine) settleRestore(ctx context.Context, j *rebuildJournal, lg bbLog) error {
	err := e.finishRestore(ctx, j, lg)
	if err != nil && errors.Is(err, errAmbiguous) {
		e.needsAttention(ctx, j, j.InstallID, fmt.Sprintf("restoring the old container after a rollback: %v", err), lg)
	}
	return err
}

// journalLog logs to a rebuild's job outside the job.
func (e *Engine) journalLog(jobID string) bbLog {
	return func(level, msg string, args ...interface{}) {
		m := fmt.Sprintf(msg, args...)
		fmt.Printf("  engine:  rebuild %s: %s\n", jobID, m)
		_ = e.store.AppendLog(&LogEntry{JobID: jobID, Timestamp: time.Now(), Level: level, Message: m})
	}
}

// oldLayoutHolds checks, in the applied and the pending view (PVE applies
// pending changes when it starts a container), that the old container is
// the recorded one and that every preserved volume is at its key. A
// mismatch wraps errAmbiguous.
func (e *Engine) oldLayoutHolds(ctx context.Context, j *rebuildJournal) error {
	if err := e.proveCT(ctx, j.OldCTID, j.OldRootGUID); err != nil {
		return fmt.Errorf("%w: %v", errAmbiguous, err)
	}
	cur, err := e.cm.GetConfigCurrent(ctx, j.OldCTID)
	if err != nil {
		return fmt.Errorf("reading CT %d config: %w", j.OldCTID, err)
	}
	pend, err := e.cm.GetConfig(ctx, j.OldCTID)
	if err != nil {
		return fmt.Errorf("reading CT %d pending config: %w", j.OldCTID, err)
	}
	if fmt.Sprint(cur["rootfs"]) != fmt.Sprint(pend["rootfs"]) {
		return fmt.Errorf("%w: CT %d has a pending change to its root disk", errAmbiguous, j.OldCTID)
	}
	for _, v := range j.Volumes {
		c, _ := cur[v.OldKey].(string)
		p, _ := pend[v.OldKey].(string)
		vol := strings.SplitN(c, ",", 2)[0]
		if vol == "" || c != p {
			return fmt.Errorf("%w: CT %d %s does not hold volume %s, or has a pending change", errAmbiguous, j.OldCTID, v.OldKey, v.Name)
		}
		id, err := e.cm.VolumeIdentity(ctx, vol)
		if err != nil {
			return fmt.Errorf("identifying %s of CT %d: %w", vol, j.OldCTID, err)
		}
		if id.GUID != v.GUID {
			return fmt.Errorf("%w: CT %d %s is not volume %s", errAmbiguous, j.OldCTID, v.OldKey, v.Name)
		}
	}
	return nil
}

// restoreOld gives the old container back the start-at-boot and running
// state recorded when it was fenced, once it is proven to be that container
// and to hold every preserved volume where it was, now and after pending
// changes. It is safe to repeat.
func (e *Engine) restoreOld(ctx context.Context, j *rebuildJournal) error {
	if err := e.oldLayoutHolds(ctx, j); err != nil {
		return err
	}
	cfg, err := e.cm.GetConfigCurrent(ctx, j.OldCTID)
	if err != nil {
		return fmt.Errorf("reading CT %d config: %w", j.OldCTID, err)
	}
	if j.FenceRecorded && j.OldOnBoot && !isTrue(cfg["onboot"]) {
		if err := e.cm.UpdateConfig(ctx, j.OldCTID, url.Values{"onboot": {"1"}}); err != nil {
			return fmt.Errorf("turning start-at-boot back on for CT %d: %w", j.OldCTID, err)
		}
	}
	if j.FenceRecorded && j.OldWasRunning {
		st, err := e.cm.Status(ctx, j.OldCTID)
		if err != nil {
			return fmt.Errorf("reading CT %d status: %w", j.OldCTID, err)
		}
		if st != "running" {
			if err := e.cm.Start(ctx, j.OldCTID); err != nil {
				return fmt.Errorf("starting CT %d: %w", j.OldCTID, err)
			}
			if st, err := e.cm.Status(ctx, j.OldCTID); err != nil || st != "running" {
				return fmt.Errorf("CT %d did not start (%s, %v)", j.OldCTID, st, err)
			}
			// Starting applied any pending change: check the layout again.
			if err := e.oldLayoutHolds(ctx, j); err != nil {
				return err
			}
		}
	}
	return nil
}

// rolledBackInstall returns the install with the names its volumes have
// after a rollback (PVE renames a volume each time it changes owner, so one
// moved there and back has a new name), or nil if none changed.
func (e *Engine) rolledBackInstall(j *rebuildJournal, lg bbLog) (*Install, error) {
	inst, err := e.store.GetInstall(j.InstallID)
	if err != nil {
		return nil, fmt.Errorf("reading install %s to record its volume names: %w", j.InstallID, err)
	}
	changed := false
	for _, v := range j.Volumes {
		for k := range inst.MountPoints {
			mp := &inst.MountPoints[k]
			if mp.Type == "volume" && mp.Name == v.Name && mp.VolumeID != v.VolumeID {
				lg("info", "Volume %s is now named %s", v.Name, v.VolumeID)
				mp.VolumeID = v.VolumeID
				changed = true
			}
		}
	}
	if !changed {
		return nil, nil
	}
	return inst, nil
}

// hasWritableBind reports whether any bind mount is writable.
func hasWritableBind(mps []MountPoint) bool {
	for _, mp := range mps {
		if mp.Type == "bind" && !mp.ReadOnly {
			return true
		}
	}
	return false
}

// settleTask waits for v's move task, if one may still be running. An
// unknown task, or a move whose task ID was never saved, is ambiguous.
func (e *Engine) settleTask(ctx context.Context, v *journalVolume, lg bbLog) error {
	if v.UPID == "" {
		return fmt.Errorf("volume %s: a move was requested but its task ID was never saved: %w", v.Name, errAmbiguous)
	}
	st, err := e.cm.TaskStatus(ctx, v.UPID)
	if err != nil {
		return fmt.Errorf("volume %s: cannot read task %s: %v: %w", v.Name, v.UPID, err, errAmbiguous)
	}
	if st.Running {
		lg("info", "Waiting for task %s...", v.UPID)
		if err := e.cm.WaitTask(ctx, v.UPID); err != nil {
			if st, err2 := e.cm.TaskStatus(ctx, v.UPID); err2 != nil || st.Running {
				return fmt.Errorf("volume %s: task %s is still running: %w", v.Name, v.UPID, errAmbiguous)
			}
		}
	}
	return nil
}

// commitBuildBeside records the result: the job completed, the install on
// the replacement, and the old container as cleanup debt, in one
// transaction. If that fails the install is marked as error and both
// containers are left as they are.
func (e *Engine) commitBuildBeside(ictx *installContext, inst *Install, app *catalog.AppManifest) {
	job := ictx.job
	j := ictx.journal
	updated := rebuiltInstall(inst, job, app)
	now := time.Now()
	prevState := job.State
	job.State = StateCompleted
	job.UpdatedAt = now
	job.CompletedAt = &now
	j.Phase = bbPhaseRetirePending
	j.ActivatePending = true
	if err := e.store.CommitBuildBeside(job, &updated, j); err != nil {
		// A commit can fail after it took effect (an I/O error on the
		// reply). Believe the database, not the error.
		if e.committed(job.ID) {
			ictx.log("warn", "Saving the result reported %v, but it was saved", err)
			*inst = updated
			ictx.info("State: %s", StateCompleted)
			return
		}
		job.State = prevState
		job.CompletedAt = nil
		j.Phase = bbPhaseWritten
		j.ActivatePending = false
		e.failAfterWrite(ictx, fmt.Sprintf("saving the result failed: %v", err))
		return
	}
	*inst = updated
	ictx.info("State: %s", StateCompleted)
}

// committed reports whether the database holds jobID's build-beside commit.
func (e *Engine) committed(jobID string) bool {
	job, err := e.store.GetJob(jobID)
	if err != nil || job.State != StateCompleted {
		return false
	}
	j, err := e.store.GetRebuildJournal(jobID)
	return err == nil && j != nil && j.Phase == bbPhaseRetirePending
}

// rebuiltInstall is inst as a successful rebuild leaves it.
func rebuiltInstall(inst *Install, job *Job, app *catalog.AppManifest) Install {
	updated := *inst
	updated.CTID = job.CTID
	updated.Status = "running"
	updated.AppVersion = app.Version
	if app.Source != "" {
		updated.AppSource = app.Source
	}
	updated.Storage = job.Storage
	updated.Bridge = job.Bridge
	updated.Cores = job.Cores
	updated.MemoryMB = job.MemoryMB
	updated.DiskGB = job.DiskGB
	updated.Hostname = job.Hostname
	updated.IPAddress = job.IPAddress
	updated.MACAddress = job.MACAddress
	updated.OnBoot = job.OnBoot
	updated.Unprivileged = job.Unprivileged
	updated.Inputs = job.Inputs
	updated.Outputs = job.Outputs
	updated.MountPoints = job.MountPoints
	updated.Devices = job.Devices
	updated.EnvVars = job.EnvVars
	updated.CPUPin = job.CPUPin
	return updated
}

// retireOld settles the debt of a committed rebuild: it applies the
// replacement's start-at-boot, then destroys the old container once it is
// proven to be this rebuild's old container (its root disk, and its MAC),
// stopped, and holding none of the preserved volumes.
// The proof is repeated before every destroy attempt. On any doubt it
// returns an error; the journal stays retire_pending and is retried later.
func (e *Engine) retireOld(ctx context.Context, j *rebuildJournal, lg bbLog) error {
	if j.Phase != bbPhaseRetirePending {
		return fmt.Errorf("rebuild %s is %s, not committed", j.JobID, j.Phase)
	}
	if err := e.activateNew(ctx, j, lg); err != nil {
		return fmt.Errorf("finishing the new container CT %d: %w", j.NewCTID, err)
	}
	status, err := e.cm.Status(ctx, j.OldCTID)
	if err != nil {
		if isContainerGone(err) {
			j.Phase = bbPhaseDone
			j.Note = "old container already gone"
			e.saveJournal(j, lg)
			return nil
		}
		return fmt.Errorf("reading CT %d: %w", j.OldCTID, err)
	}
	if status != "stopped" {
		return fmt.Errorf("CT %d is %s; it was stopped for the rebuild, so something started it again", j.OldCTID, status)
	}
	prove := func() error {
		if err := e.proveCT(ctx, j.OldCTID, j.OldRootGUID); err != nil {
			return err
		}
		cfg, err := e.cm.GetConfigCurrent(ctx, j.OldCTID)
		if err != nil {
			return fmt.Errorf("reading CT %d config: %w", j.OldCTID, err)
		}
		if j.OldHWAddr != "" {
			net0, _ := cfg["net0"].(string)
			if !strings.EqualFold(extractHWAddr(net0), j.OldHWAddr) {
				return fmt.Errorf("CT %d no longer has MAC %s; it may be a different container", j.OldCTID, j.OldHWAddr)
			}
		}
		held, err := e.holdsPreserved(ctx, j.OldCTID, j.guids())
		if err != nil {
			return err
		}
		if held {
			return fmt.Errorf("CT %d still refers to a preserved volume", j.OldCTID)
		}
		return nil
	}
	if err := e.destroyProven(ctx, j.OldCTID, prove, lg); err != nil {
		return err
	}
	j.Phase = bbPhaseDone
	j.Note = "old container removed"
	e.saveJournal(j, lg)
	return nil
}

// reownBindMounts re-owns writable bind mounts for an unprivileged
// replacement. Create skips this during a build-beside rebuild so that it
// happens after the write boundary.
func (e *Engine) reownBindMounts(ictx *installContext) error {
	if !ictx.job.Unprivileged {
		return nil
	}
	var binds []MountPointOption
	for _, mp := range ictx.job.MountPoints {
		// A read-only mount still lets chown change the host folder, so
		// only writable ones are re-owned (hasWritableBind marks those as
		// shared data).
		if mp.Type == "bind" && !mp.ReadOnly {
			binds = append(binds, MountPointOption{Index: mp.Index, Type: mp.Type, HostPath: mp.HostPath,
				MountPath: mp.MountPath, ReadOnly: mp.ReadOnly, SharedHostPath: mp.SharedHostPath})
		}
	}
	if len(binds) == 0 {
		return nil
	}
	return chownBindMounts(binds, ictx.info, ictx.warn)
}

// recoverRebuilds settles every unfinished build-beside rebuild after a
// restart. It runs before the service accepts requests.
func (e *Engine) recoverRebuilds(journals []*rebuildJournal) {
	for _, j := range journals {
		jobID := j.JobID
		lg := func(level, msg string, args ...interface{}) {
			m := fmt.Sprintf(msg, args...)
			fmt.Printf("  engine:  rebuild %s: %s\n", jobID, m)
			_ = e.store.AppendLog(&LogEntry{JobID: jobID, Timestamp: time.Now(), Level: level, Message: m})
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		switch j.Phase {
		case bbPhaseNeedsAttention:
			lg("warn", "Still waiting for a human: %s. Volumes: %s", j.Note, j.describe())
		case bbPhaseRetirePending:
			if err := e.retireOld(ctx, j, lg); err != nil {
				lg("warn", "Old container CT %d not removed yet: %v", j.OldCTID, err)
			} else {
				lg("info", "Old container CT %d removed", j.OldCTID)
			}
		case bbPhaseWritten:
			e.needsAttention(ctx, j, j.InstallID, "the service restarted after the new container was started; its data may have changed", lg)
		case bbPhaseRestoring:
			if err := e.settleRestore(ctx, j, lg); err != nil {
				lg("warn", "Old container CT %d not restored yet: %v", j.OldCTID, err)
			} else {
				lg("info", "Old container CT %d restored", j.OldCTID)
			}
		default:
			lg("warn", "The service restarted during the rebuild (%s); rolling back", j.Phase)
			// A replacement whose create was sent but never confirmed holds no
			// volumes (moves start only once the journal has it), and nothing
			// proves it is ours, so it is reported, not removed.
			if j.NewCTID == 0 && j.CandidateCTID > 0 {
				if _, err := e.cm.Status(ctx, j.CandidateCTID); !isContainerGone(err) {
					lg("warn", "CT %d may have been created for this rebuild, but that was never confirmed, so it is not removed automatically. Check it by hand.", j.CandidateCTID)
				}
			}
			if err := e.rollBack(ctx, j, lg); errors.Is(err, errRestorePending) {
				lg("warn", "Rolled back, but %v; retried at the next start", err)
			} else if err != nil {
				e.needsAttention(ctx, j, j.InstallID, fmt.Sprintf("interrupted rebuild could not be rolled back: %v", err), lg)
			} else {
				lg("info", "Rolled back: the install's data is back in CT %d", j.OldCTID)
			}
		}
		cancel()
	}
}

// rootGUID returns the ZFS guid of ctid's root disk, or "" when its storage
// has none.
func (e *Engine) rootGUID(ctx context.Context, ctid int) (string, error) {
	cfg, err := e.cm.GetConfigCurrent(ctx, ctid)
	if err != nil {
		return "", err
	}
	s, _ := cfg["rootfs"].(string)
	vol := strings.SplitN(s, ",", 2)[0]
	if vol == "" {
		return "", fmt.Errorf("CT %d has no root disk", ctid)
	}
	id, err := e.cm.VolumeIdentity(ctx, vol)
	if errors.Is(err, ErrNoVolumeIdentity) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return id.GUID, nil
}

// proveCT checks that ctid is the container a rebuild recorded, by the ZFS
// guid of its root disk. Without a recorded guid nothing is proven.
func (e *Engine) proveCT(ctx context.Context, ctid int, rootGUID string) error {
	if rootGUID == "" {
		return fmt.Errorf("no root-disk identity was recorded for CT %d, so it cannot be proven to be the same container", ctid)
	}
	g, err := e.rootGUID(ctx, ctid)
	if err != nil {
		return fmt.Errorf("identifying the root disk of CT %d: %w", ctid, err)
	}
	if g != rootGUID {
		return fmt.Errorf("CT %d's root disk is not the one recorded; it is a different container", ctid)
	}
	return nil
}

// destroyProven destroys ctid after it is stopped and prove passes, and
// repeats both before every retry: a destroy whose reply was lost may have
// worked, and the ID may already belong to another container. A container
// that is gone counts as destroyed.
func (e *Engine) destroyProven(ctx context.Context, ctid int, prove func() error, lg bbLog) error {
	var err error
	for attempt := 0; attempt < destroyAttempts; attempt++ {
		if attempt > 0 {
			retrySleep(3 * time.Second)
		}
		status, serr := e.cm.Status(ctx, ctid)
		if serr != nil {
			if isContainerGone(serr) {
				return nil
			}
			return fmt.Errorf("reading CT %d: %w", ctid, serr)
		}
		if status != "stopped" {
			return fmt.Errorf("CT %d is %s, not stopped", ctid, status)
		}
		if perr := prove(); perr != nil {
			return perr
		}
		err = e.cm.Destroy(ctx, ctid)
		if err == nil || isContainerGone(err) {
			return nil
		}
		lg("warn", "Destroy attempt %d for CT %d failed: %v", attempt+1, ctid, err)
	}
	return err
}

// activateNew applies the install's start-at-boot setting to a committed
// replacement. It reads the setting from the install, so a change saved
// since the commit wins; it runs under the install's reservation or before
// the service accepts requests. It is safe to repeat.
func (e *Engine) activateNew(ctx context.Context, j *rebuildJournal, lg bbLog) error {
	if !j.ActivatePending {
		return nil
	}
	inst, err := e.store.GetInstall(j.InstallID)
	if err != nil {
		return fmt.Errorf("reading install %s: %w", j.InstallID, err)
	}
	if inst.CTID == j.NewCTID && inst.Status != "uninstalled" {
		if err := e.proveCT(ctx, j.NewCTID, j.NewRootGUID); err != nil {
			return err
		}
		cfg, err := e.cm.GetConfigCurrent(ctx, j.NewCTID)
		if err != nil {
			return fmt.Errorf("reading CT %d config: %w", j.NewCTID, err)
		}
		if isTrue(cfg["onboot"]) != inst.OnBoot {
			v := "0"
			if inst.OnBoot {
				v = "1"
			}
			if err := e.cm.UpdateConfig(ctx, j.NewCTID, url.Values{"onboot": {v}}); err != nil {
				return err
			}
		}
	}
	j.ActivatePending = false
	if err := e.store.PutRebuildJournal(j); err != nil {
		j.ActivatePending = true
		return fmt.Errorf("saving rebuild journal: %w", err)
	}
	return nil
}

// mountOptions parses a mount point value ("vol,mp=/x,ro=1") into its options.
func mountOptions(v string) map[string]string {
	opts := map[string]string{}
	parts := strings.Split(v, ",")
	for _, p := range parts[1:] {
		if k, val, ok := strings.Cut(p, "="); ok {
			opts[k] = val
		}
	}
	return opts
}

func access(ro bool) string {
	if ro {
		return "read-only"
	}
	return "writable"
}

// sameVolumeLayout checks that app declares the install's data volumes as
// recorded: none added or removed, same type, path, access and size, in the
// same order. A volume the user replaced with a host folder is recorded as a
// bind mount and stays one.
func sameVolumeLayout(recorded []MountPoint, app *catalog.AppManifest) error {
	byName := map[string]MountPoint{}
	for _, mp := range recorded {
		byName[mp.Name] = mp
	}
	declared := map[string]bool{}
	var order []string
	for _, vs := range app.Volumes {
		typ := vs.Type
		if typ == "" {
			typ = "volume"
		}
		rec, ok := byName[vs.Name]
		if !ok {
			if typ == "volume" {
				return fmt.Errorf("adds data volume %s", vs.Name)
			}
			continue
		}
		declared[vs.Name] = true
		order = append(order, vs.Name)
		if rec.Type != "volume" {
			continue
		}
		switch {
		case typ != "volume":
			return fmt.Errorf("turns data volume %s into a %s mount", vs.Name, typ)
		case vs.MountPath != rec.MountPath:
			return fmt.Errorf("moves data volume %s from %s to %s", vs.Name, rec.MountPath, vs.MountPath)
		case vs.ReadOnly != rec.ReadOnly:
			return fmt.Errorf("makes data volume %s %s", vs.Name, access(vs.ReadOnly))
		case rec.SizeGB != 0 && vs.SizeGB != rec.SizeGB:
			return fmt.Errorf("changes the size of data volume %s from %d GB to %d GB", vs.Name, rec.SizeGB, vs.SizeGB)
		}
	}
	var recOrder []string
	sorted := append([]MountPoint(nil), recorded...)
	sort.SliceStable(sorted, func(a, b int) bool { return sorted[a].Index < sorted[b].Index })
	for _, mp := range sorted {
		if mp.Type == "volume" && !declared[mp.Name] {
			return fmt.Errorf("removes data volume %s", mp.Name)
		}
		if declared[mp.Name] {
			recOrder = append(recOrder, mp.Name)
		}
	}
	if !sameStrings(order, recOrder) {
		return fmt.Errorf("reorders its volumes (%s, was %s)", strings.Join(order, ", "), strings.Join(recOrder, ", "))
	}
	return nil
}
