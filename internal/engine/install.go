package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/battlewithbytes/pve-appstore/internal/catalog"
	"github.com/battlewithbytes/pve-appstore/internal/pct"
)

// builtinFormats maps format names to pre-compiled regexes and error messages.
var builtinFormats = map[string]struct {
	re  *regexp.Regexp
	msg string
}{
	"ipv4":     {regexp.MustCompile(`^(\d{1,3}\.){3}\d{1,3}$`), "must be a valid IPv4 address"},
	"cidr":     {regexp.MustCompile(`^(\d{1,3}\.){3}\d{1,3}/\d{1,2}$`), "must be a valid CIDR (e.g. 192.168.1.0/24)"},
	"url":      {regexp.MustCompile(`^https?://\S+$`), "must be a valid URL (http:// or https://)"},
	"email":    {regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`), "must be a valid email address"},
	"hostname": {regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?)*$`), "must be a valid hostname"},
}

// installSteps defines the ordered state machine for an install job.
// Each step returns the next state or an error (which moves to "failed").
// StateReadVolumeIDs is the state for reading volume IDs after container creation.
const StateReadVolumeIDs = "read_volume_ids"

// StateSetupGPURuntime is the state for configuring GPU libraries inside the container.
const StateSetupGPURuntime = "setup_gpu_runtime"

// pipelineStep is one state of the install state machine.
type pipelineStep struct {
	state string
	fn    func(ctx *installContext) error
}

var installSteps = []pipelineStep{
	{StateValidateRequest, stepValidateRequest},
	{StateValidateManifest, stepValidateManifest},
	{StateValidatePlacement, stepValidatePlacement},
	{StateAllocateCTID, stepAllocateCTID},
	{StateCreateContainer, stepCreateContainer},
	{StateReadVolumeIDs, stepReadVolumeIDs},
	{StateConfigureContainer, stepConfigureContainer},
	{StateStartContainer, stepStartContainer},
	{StateWaitForNetwork, stepWaitForNetwork},
	{StateSetupGPURuntime, stepSetupGPURuntime},
	{StateInstallBasePkgs, stepInstallBasePackages},
	{StatePushAssets, stepPushAssets},
	{StateProvision, stepProvision},
	{StateHealthcheck, stepHealthcheck},
	{StateCollectOutputs, stepCollectOutputs},
}

// installContext carries state through the install pipeline.
type installContext struct {
	ctx        context.Context
	engine     *Engine
	job        *Job
	manifest   *catalog.AppManifest
	hwAddr     string // MAC address to preserve across recreates
	ctidLocked bool   // true when ctidMu is held between allocate→create
	// buildBeside: create the container stopped, with onboot=0, without the
	// managed volumes (they are moved in) and without re-owning bind mounts
	// (that happens after the write boundary). See build_beside.go.
	buildBeside bool
	journal     *rebuildJournal
	// keepCreated, when set, says why the container this job created must
	// not be destroyed by failure or cancel cleanup.
	keepCreated string
	// holdFinish defers the job's terminal state (see finish); heldState is
	// the state a failure or cancel asked for meanwhile.
	holdFinish bool
	heldState  string
}

func (ctx *installContext) log(level, msg string, args ...interface{}) {
	message := fmt.Sprintf(msg, args...)
	ctx.engine.store.AppendLog(&LogEntry{
		JobID:     ctx.job.ID,
		Timestamp: time.Now(),
		Level:     level,
		Message:   message,
	})
}

func (ctx *installContext) info(msg string, args ...interface{}) {
	ctx.log("info", msg, args...)
}

func (ctx *installContext) warn(msg string, args ...interface{}) {
	ctx.log("warn", msg, args...)
}

func (ctx *installContext) transition(state string) {
	ctx.job.State = state
	ctx.job.UpdatedAt = time.Now()
	ctx.engine.store.UpdateJob(ctx.job)
	ctx.info("State: %s", state)
}

// runInstall executes the full install pipeline for a job.
func (e *Engine) runInstall(bgCtx context.Context, job *Job) {
	app, ok := e.catalog.Get(job.AppID)
	if !ok {
		job.State = StateFailed
		job.Error = fmt.Sprintf("app %q not found in catalog", job.AppID)
		now := time.Now()
		job.UpdatedAt = now
		job.CompletedAt = &now
		e.store.UpdateJob(job)
		return
	}

	ctx := &installContext{
		ctx:      bgCtx,
		engine:   e,
		job:      job,
		manifest: app,
		hwAddr:   job.MACAddress,
	}

	ctx.info("Starting install of %s (%s)", app.Name, app.ID)

	if !e.runPipeline(ctx, installSteps) {
		return
	}

	// Success
	ctx.transition(StateCompleted)
	now := time.Now()
	ctx.job.CompletedAt = &now
	e.store.UpdateJob(ctx.job)

	// Record the installation with all enriched fields
	e.store.CreateInstall(&Install{
		ID:           ctx.job.ID,
		AppID:        ctx.job.AppID,
		AppName:      ctx.job.AppName,
		AppVersion:   ctx.manifest.Version,
		CTID:         ctx.job.CTID,
		Node:         ctx.job.Node,
		Pool:         ctx.job.Pool,
		Storage:      ctx.job.Storage,
		Bridge:       ctx.job.Bridge,
		Cores:        ctx.job.Cores,
		MemoryMB:     ctx.job.MemoryMB,
		DiskGB:       ctx.job.DiskGB,
		Hostname:     ctx.job.Hostname,
		IPAddress:    ctx.job.IPAddress,
		MACAddress:   ctx.job.MACAddress,
		OnBoot:       ctx.job.OnBoot,
		Unprivileged: ctx.job.Unprivileged,
		Inputs:       ctx.job.Inputs,
		Outputs:      ctx.job.Outputs,
		MountPoints:  ctx.job.MountPoints,
		Devices:      ctx.job.Devices,
		EnvVars:      ctx.job.EnvVars,
		CPUPin:       ctx.job.CPUPin,
		AppSource:    ctx.job.AppSource,
		Status:       "running",
		CreatedAt:    now,
	})

	ctx.info("Install complete! Container %d is running.", ctx.job.CTID)
}

func stepValidateRequest(ctx *installContext) error {
	if ctx.job.AppID == "" {
		return fmt.Errorf("app_id is required")
	}

	// Validate user inputs against manifest rules
	if err := validateInputs(ctx.manifest, ctx.job.Inputs); err != nil {
		return err
	}

	// Validate CPU pinning if specified
	if ctx.job.CPUPin != "" {
		if err := ValidateCPUPin(ctx.job.CPUPin); err != nil {
			return err
		}
		// Auto-adjust cores to match pinned CPU count — you can't schedule
		// more vCPUs than physical cores you're pinned to.
		pinCount := CountPinnedCPUs(ctx.job.CPUPin)
		if pinCount > 0 && ctx.job.Cores > pinCount {
			ctx.info("Adjusting cores from %d to %d to match CPU pin %q", ctx.job.Cores, pinCount, ctx.job.CPUPin)
			ctx.job.Cores = pinCount
		}
	}

	if err := validateCommonInputs(ctx.job.Hostname, ctx.job.Bridge, ctx.job.IPAddress, ctx.job.MACAddress, ctx.job.EnvVars, ctx.job.Devices); err != nil {
		return err
	}

	ctx.info("Request validated for app %s", ctx.job.AppID)
	return nil
}

// validateInputs checks user-supplied input values against manifest InputSpec rules.
func validateInputs(manifest *catalog.AppManifest, inputs map[string]string) error {
	for _, inp := range manifest.Inputs {
		val, provided := inputs[inp.Key]

		// Required check
		if inp.Required && (!provided || val == "") {
			return fmt.Errorf("input %q is required", inp.Key)
		}

		// Skip further validation if not provided or empty
		if !provided || val == "" {
			continue
		}

		v := inp.Validation
		if v == nil {
			continue
		}

		switch inp.Type {
		case "number":
			num, err := strconv.ParseFloat(val, 64)
			if err != nil {
				return fmt.Errorf("input %q: invalid number %q", inp.Key, val)
			}
			if v.Min != nil && num < *v.Min {
				return fmt.Errorf("input %q: value %g is below minimum %g", inp.Key, num, *v.Min)
			}
			if v.Max != nil && num > *v.Max {
				return fmt.Errorf("input %q: value %g exceeds maximum %g", inp.Key, num, *v.Max)
			}
		case "string", "secret":
			if v.MinLength != nil && len(val) < *v.MinLength {
				return fmt.Errorf("input %q: must be at least %d characters (got %d)", inp.Key, *v.MinLength, len(val))
			}
			if v.MaxLength != nil && len(val) > *v.MaxLength {
				return fmt.Errorf("input %q: must be at most %d characters (got %d)", inp.Key, *v.MaxLength, len(val))
			}
			if v.Regex != "" {
				re, err := regexp.Compile(v.Regex)
				if err != nil {
					return fmt.Errorf("input %q: invalid regex %q: %w", inp.Key, v.Regex, err)
				}
				if !re.MatchString(val) {
					return fmt.Errorf("input %q: value does not match pattern %q", inp.Key, v.Regex)
				}
			}
			if v.Format != "" {
				if f, ok := builtinFormats[v.Format]; ok {
					if !f.re.MatchString(val) {
						return fmt.Errorf("input %q: %s (got %q)", inp.Key, f.msg, val)
					}
				}
			}
		}

		if len(v.Enum) > 0 {
			found := false
			for _, e := range v.Enum {
				if val == e {
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("input %q: value %q is not one of the allowed options", inp.Key, val)
			}
		}
	}
	return nil
}

// ValidateCPUPin validates a CPU pinning specification string.
// Accepted formats: single CPUs ("0,2,4"), ranges ("0-3"), or a mix ("0-3,8-11").
// All CPU IDs must be >= 0 and < runtime.NumCPU(). Ranges must be ascending.
func ValidateCPUPin(pin string) error {
	pin = strings.TrimSpace(pin)
	if pin == "" {
		return nil
	}
	numCPUs := runtime.NumCPU()
	tokens := strings.Split(pin, ",")
	for _, tok := range tokens {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			return fmt.Errorf("cpu_pin: empty token in %q", pin)
		}
		if strings.Contains(tok, "-") {
			parts := strings.SplitN(tok, "-", 2)
			if len(parts) != 2 {
				return fmt.Errorf("cpu_pin: invalid range %q", tok)
			}
			lo, err := strconv.Atoi(strings.TrimSpace(parts[0]))
			if err != nil {
				return fmt.Errorf("cpu_pin: invalid number in range %q", tok)
			}
			hi, err := strconv.Atoi(strings.TrimSpace(parts[1]))
			if err != nil {
				return fmt.Errorf("cpu_pin: invalid number in range %q", tok)
			}
			if lo < 0 || hi < 0 {
				return fmt.Errorf("cpu_pin: negative CPU ID in %q", tok)
			}
			if lo > hi {
				return fmt.Errorf("cpu_pin: range %q is not ascending (low=%d > high=%d)", tok, lo, hi)
			}
			if hi >= numCPUs {
				return fmt.Errorf("cpu_pin: CPU %d exceeds host CPU count (%d)", hi, numCPUs)
			}
		} else {
			cpuID, err := strconv.Atoi(tok)
			if err != nil {
				return fmt.Errorf("cpu_pin: invalid CPU ID %q", tok)
			}
			if cpuID < 0 {
				return fmt.Errorf("cpu_pin: negative CPU ID %d", cpuID)
			}
			if cpuID >= numCPUs {
				return fmt.Errorf("cpu_pin: CPU %d exceeds host CPU count (%d)", cpuID, numCPUs)
			}
		}
	}
	return nil
}

// CountPinnedCPUs returns the number of individual CPUs in a pinning spec.
// e.g. "0" -> 1, "0,2" -> 2, "0-3" -> 4, "0-3,8-11" -> 8.
func CountPinnedCPUs(pin string) int {
	pin = strings.TrimSpace(pin)
	if pin == "" {
		return 0
	}
	count := 0
	for _, tok := range strings.Split(pin, ",") {
		tok = strings.TrimSpace(tok)
		if strings.Contains(tok, "-") {
			parts := strings.SplitN(tok, "-", 2)
			lo, _ := strconv.Atoi(strings.TrimSpace(parts[0]))
			hi, _ := strconv.Atoi(strings.TrimSpace(parts[1]))
			count += hi - lo + 1
		} else {
			count++
		}
	}
	return count
}

func stepValidateManifest(ctx *installContext) error {
	if err := ctx.manifest.Validate(); err != nil {
		return fmt.Errorf("manifest validation: %w", err)
	}
	// Checked again when the container is configured; checking here keeps a
	// rebuild from destroying the old container for a recipe that cannot work.
	if err := ValidateExtraConfig(ctx.manifest.LXC.ExtraConfig); err != nil {
		return fmt.Errorf("extra LXC config: %w", err)
	}
	ctx.info("Manifest validated: %s v%s", ctx.manifest.Name, ctx.manifest.Version)
	return nil
}

func stepValidatePlacement(ctx *installContext) error {
	// Validate that storage and bridge are set
	if ctx.job.Storage == "" {
		return fmt.Errorf("storage is required")
	}
	if ctx.job.Bridge == "" {
		return fmt.Errorf("bridge is required")
	}

	// Verify storage exists on the host
	if _, err := ctx.engine.cm.GetStorageInfo(ctx.ctx, ctx.job.Storage); err != nil {
		available, _ := ctx.engine.cm.ListStorages(ctx.ctx)
		names := make([]string, len(available))
		for i, s := range available {
			names[i] = s.ID
		}
		return fmt.Errorf("storage %q does not exist (available: %s)", ctx.job.Storage, strings.Join(names, ", "))
	}

	// Verify bridge exists on the host
	bridges, err := ctx.engine.cm.ListBridges(ctx.ctx)
	if err != nil {
		return fmt.Errorf("cannot verify bridge %q: %w", ctx.job.Bridge, err)
	}
	{
		found := false
		for _, b := range bridges {
			if b.Name == ctx.job.Bridge {
				found = true
				break
			}
		}
		if !found {
			names := make([]string, len(bridges))
			for i, b := range bridges {
				names[i] = b.Name
			}
			return fmt.Errorf("bridge %q does not exist (available: %s)", ctx.job.Bridge, strings.Join(names, ", "))
		}
	}

	ctx.info("Placement: storage=%s bridge=%s pool=%s", ctx.job.Storage, ctx.job.Bridge, ctx.job.Pool)
	return nil
}

func stepAllocateCTID(ctx *installContext) error {
	// Lock to serialize CTID allocation + container creation across concurrent jobs.
	// Proxmox /cluster/nextid returns the same ID until a container is actually created,
	// so we must hold the lock until Create() completes in the next step.
	ctx.engine.ctidMu.Lock()
	ctx.ctidLocked = true

	ctid, err := ctx.engine.cm.AllocateCTID(ctx.ctx)
	if err != nil {
		ctx.engine.ctidMu.Unlock()
		ctx.ctidLocked = false
		return fmt.Errorf("allocating CTID: %w", err)
	}
	ctx.job.CTID = ctid
	ctx.job.UpdatedAt = time.Now()
	// Record the candidate before Create is sent, so restart recovery knows
	// which ID a create may have used.
	unrecorded := func(err error) error {
		// Nothing was created with it: the job does not hold the ID.
		ctx.job.CTID = 0
		ctx.engine.ctidMu.Unlock()
		ctx.ctidLocked = false
		return fmt.Errorf("recording allocated CTID %d: %w", ctid, err)
	}
	if err := ctx.engine.store.UpdateJob(ctx.job); err != nil {
		return unrecorded(err)
	}
	if j := ctx.journal; ctx.buildBeside && j != nil {
		j.CandidateCTID = ctid
		if err := ctx.engine.store.PutRebuildJournal(j); err != nil {
			j.CandidateCTID = 0
			return unrecorded(err)
		}
	}
	ctx.info("Allocated CTID: %d", ctid)
	return nil
}

func stepCreateContainer(ctx *installContext) error {
	// Unlock ctidMu when done — acquired in stepAllocateCTID.
	defer func() {
		ctx.engine.ctidMu.Unlock()
		ctx.ctidLocked = false
	}()

	// Resolve OS template (handles both short names like "debian-12" and
	// full volid paths — auto-downloads if not found locally)
	template := ctx.manifest.LXC.OSTemplate
	ctx.info("Resolving template %q (will download if needed)...", template)
	template = ctx.engine.cm.ResolveTemplate(ctx.ctx, template, ctx.job.Storage)

	opts := CreateOptions{
		CTID:         ctx.job.CTID,
		OSTemplate:   template,
		Storage:      ctx.job.Storage,
		RootFSSize:   ctx.job.DiskGB,
		Cores:        ctx.job.Cores,
		MemoryMB:     ctx.job.MemoryMB,
		Bridge:       ctx.job.Bridge,
		HWAddr:       ctx.hwAddr,
		Hostname:     ctx.job.Hostname,
		IPAddress:    ctx.job.IPAddress,
		Unprivileged: ctx.job.Unprivileged,
		Pool:         ctx.job.Pool,
		Features:     ctx.manifest.LXC.Defaults.Features,
		OnBoot:       ctx.job.OnBoot && !ctx.buildBeside,
		Tags:         ctx.createTags(),
	}

	// Mount points are pre-built on the job (by StartInstall or Reinstall).
	// Bind mounts must be applied post-creation via pct set because the
	// Proxmox API restricts "mount point type bind" to root@pam only.
	var bindMounts []MountPointOption
	for _, mp := range ctx.job.MountPoints {
		mpStorage := mp.Storage
		if mpStorage == "" {
			mpStorage = ctx.job.Storage
		}
		opt := MountPointOption{
			Index:          mp.Index,
			Type:           mp.Type,
			MountPath:      mp.MountPath,
			Storage:        mpStorage,
			SizeGB:         mp.SizeGB,
			VolumeID:       mp.VolumeID,
			HostPath:       mp.HostPath,
			ReadOnly:       mp.ReadOnly,
			SharedHostPath: mp.SharedHostPath,
		}
		if mp.Type == "bind" {
			bindMounts = append(bindMounts, opt)
		} else if !ctx.buildBeside {
			opts.MountPoints = append(opts.MountPoints, opt)
		}
	}
	if len(ctx.job.MountPoints) > 0 {
		ctx.info("Configuring %d mount(s) (%d managed, %d bind)", len(ctx.job.MountPoints), len(opts.MountPoints), len(bindMounts))
	}

	ctx.info("Creating container %d (template=%s, %d cores, %d MB, %d GB)",
		opts.CTID, template, opts.Cores, opts.MemoryMB, opts.RootFSSize)

	// Create is not cancellable: a cancelled request can still leave Proxmox
	// creating the container, and then nobody would know this job owns it.
	if err := ctx.engine.cm.Create(context.WithoutCancel(ctx.ctx), opts); err != nil {
		ctx.warn("Creating CT %d failed; Proxmox may have left a partial container. It will not be destroyed automatically.", opts.CTID)
		return err
	}
	if err := ctx.recordCreated(opts.CTID); err != nil {
		return err
	}

	// Apply bind mounts post-creation via pct set (requires sudo/nsenter)
	for _, bm := range bindMounts {
		ctx.info("Bind mount mp%d: %s → %s", bm.Index, bm.HostPath, bm.MountPath)
		// Ensure host path exists before mounting (LXC pre-start hook fails otherwise)
		if err := pct.Mkdir(bm.HostPath); err != nil {
			return fmt.Errorf("bind mount mp%d: mkdir %s: %w", bm.Index, bm.HostPath, err)
		}
		if err := ctx.engine.cm.MountHostPath(ctx.job.CTID, bm.Index, bm.HostPath, bm.MountPath, bm.ReadOnly); err != nil {
			return fmt.Errorf("bind mount mp%d (%s): %w", bm.Index, bm.HostPath, err)
		}
	}

	// For unprivileged containers, chown bind mount host paths to the
	// container's mapped root UID (100000:100000) so the container's root
	// can write to them. Without this, chown operations inside the container
	// fail with EPERM because the host directories are owned by real UID 0.
	if ctx.job.Unprivileged && len(bindMounts) > 0 && !ctx.buildBeside {
		if err := chownBindMountsForUnprivileged(bindMounts, ctx.info, ctx.warn); err != nil {
			return err
		}
	}

	ctx.info("Container %d created", ctx.job.CTID)
	return nil
}

// chownBindMountsForUnprivileged chowns bind mount host paths to UID/GID
// 100000:100000 (the standard unprivileged container root mapping).
func chownBindMountsForUnprivileged(mounts []MountPointOption, info func(string, ...interface{}), warn func(string, ...interface{})) error {
	for _, bm := range mounts {
		if bm.SharedHostPath {
			info("Skipping chown on %s (shared_host_path: preserving host ownership)", bm.HostPath)
			continue
		}
		info("Setting ownership on %s for unprivileged container", bm.HostPath)
		if err := pct.Chown(bm.HostPath, 100000, 100000, true); err != nil {
			warn("chown %s: %v", bm.HostPath, err)
			// Non-fatal — the install may still succeed if the app doesn't need to write here
		}
	}
	return nil
}

func stepReadVolumeIDs(ctx *installContext) error {
	// Only need to read volume IDs for managed volumes (not bind mounts)
	hasManagedVolumes := false
	for _, mp := range ctx.job.MountPoints {
		if mp.Type == "volume" {
			hasManagedVolumes = true
			break
		}
	}
	if !hasManagedVolumes {
		return nil
	}

	config, err := ctx.engine.cm.GetConfig(ctx.ctx, ctx.job.CTID)
	if err != nil {
		ctx.warn("Failed to read container config for volume IDs: %v", err)
		return nil // non-fatal
	}

	for i := range ctx.job.MountPoints {
		if ctx.job.MountPoints[i].Type == "bind" {
			continue
		}
		key := fmt.Sprintf("mp%d", ctx.job.MountPoints[i].Index)
		val, ok := config[key]
		if !ok {
			continue
		}
		// Value format: "local-lvm:vm-104-disk-1,mp=/mnt/media,..." — extract the volume ID
		valStr, ok := val.(string)
		if !ok {
			continue
		}
		parts := strings.SplitN(valStr, ",", 2)
		if len(parts) > 0 {
			ctx.job.MountPoints[i].VolumeID = parts[0]
			ctx.info("Volume %s (%s): %s", ctx.job.MountPoints[i].Name, key, parts[0])
		}
	}

	ctx.engine.store.UpdateJob(ctx.job)
	return nil
}

func stepConfigureContainer(ctx *installContext) error {
	// Apply device passthrough via pct set (bypasses Proxmox API root@pam restriction)
	if len(ctx.job.Devices) > 0 {
		ctx.info("Configuring %d device passthrough(s) via pct set...", len(ctx.job.Devices))
		if err := ctx.engine.cm.ConfigureDevices(ctx.job.CTID, ctx.job.Devices); err != nil {
			return fmt.Errorf("configuring devices: %w", err)
		}

		// If NVIDIA devices are present, bind-mount host NVIDIA libraries into the container
		if hasNvidiaDevices(ctx.job.Devices) {
			libPath, err := resolveNvidiaLibPath()
			if err != nil {
				ctx.warn("Could not resolve NVIDIA libraries: %v — GPU may not work inside container", err)
			} else if libPath != "" {
				// Find next free mount point index (after job's mount points)
				nextMP := len(ctx.job.MountPoints)
				ctx.info("Bind-mounting NVIDIA libraries from %s to %s (mp%d)", libPath, nvidiaContainerLibPath, nextMP)
				if err := ctx.engine.cm.MountHostPath(ctx.job.CTID, nextMP, libPath, nvidiaContainerLibPath, true); err != nil {
					ctx.warn("Failed to mount NVIDIA libraries: %v — GPU may not work inside container", err)
				}
			}
		}
	}
	// Apply extra LXC config lines from the manifest (e.g. TUN device, cgroup rules)
	if len(ctx.manifest.LXC.ExtraConfig) > 0 {
		if err := ValidateExtraConfig(ctx.manifest.LXC.ExtraConfig); err != nil {
			return fmt.Errorf("extra LXC config validation failed: %w", err)
		}

		ctx.info("Applying %d extra LXC config line(s)...", len(ctx.manifest.LXC.ExtraConfig))
		if err := ctx.engine.cm.AppendLXCConfig(ctx.job.CTID, ctx.manifest.LXC.ExtraConfig); err != nil {
			return fmt.Errorf("applying extra LXC config: %w", err)
		}
	}

	// Apply CPU pinning if specified
	if ctx.job.CPUPin != "" {
		ctx.info("Applying CPU pinning: cpuset.cpus = %s", ctx.job.CPUPin)
		lines := []string{
			fmt.Sprintf("lxc.cgroup2.cpuset.cpus: %s", ctx.job.CPUPin),
		}
		if err := ctx.engine.cm.AppendLXCConfig(ctx.job.CTID, lines); err != nil {
			return fmt.Errorf("applying CPU pinning: %w", err)
		}
	}

	ctx.info("Container %d configured", ctx.job.CTID)
	return nil
}

// stepSetupGPURuntime configures the GPU runtime inside the container after it starts.
// For NVIDIA: creates an ldconfig entry so the container can find the mounted libraries.
func stepSetupGPURuntime(ctx *installContext) error {
	if !hasNvidiaDevices(ctx.job.Devices) {
		return nil // no NVIDIA devices, nothing to do
	}

	ctx.info("Setting up NVIDIA runtime inside container...")

	// Create ldconfig entry for the mounted library path
	ldconfContent := nvidiaContainerLibPath + "\n"
	cmds := [][]string{
		{"mkdir", "-p", "/etc/ld.so.conf.d"},
		{"sh", "-c", fmt.Sprintf("echo '%s' > %s", ldconfContent, nvidiaLdconfPath)},
		{"ldconfig"},
	}

	for _, cmd := range cmds {
		result, err := ctx.engine.cm.Exec(ctx.job.CTID, cmd)
		if err != nil {
			ctx.warn("GPU runtime setup command failed: %v", err)
			return nil // non-fatal
		}
		if result.ExitCode != 0 {
			ctx.warn("GPU runtime command %v exited %d: %s", cmd, result.ExitCode, result.Output)
		}
	}

	// Verify NVIDIA is accessible
	result, err := ctx.engine.cm.Exec(ctx.job.CTID, []string{"nvidia-smi", "--query-gpu=name", "--format=csv,noheader"})
	if err == nil && result.ExitCode == 0 {
		gpuName := strings.TrimSpace(result.Output)
		ctx.info("NVIDIA GPU accessible inside container: %s", gpuName)
	} else {
		// nvidia-smi may not be in the mounted libs; try via library check
		result2, err2 := ctx.engine.cm.Exec(ctx.job.CTID, []string{"ldconfig", "-p"})
		if err2 == nil && strings.Contains(result2.Output, "libcuda") {
			ctx.info("NVIDIA CUDA libraries available (ldconfig confirms libcuda)")
		} else {
			ctx.warn("NVIDIA GPU libraries may not be fully available inside container")
		}
	}

	return nil
}

func stepStartContainer(ctx *installContext) error {
	ctx.info("Starting container %d...", ctx.job.CTID)
	if err := ctx.engine.cm.Start(ctx.ctx, ctx.job.CTID); err != nil {
		return err
	}
	ctx.info("Container %d started", ctx.job.CTID)
	return nil
}

func stepWaitForNetwork(ctx *installContext) error {
	ctx.info("Waiting for network in container %d...", ctx.job.CTID)

	// Phase 1: Wait for an IP address (up to 30s)
	var ip string
	for i := 0; i < 15; i++ {
		got, err := ctx.engine.cm.GetIP(ctx.job.CTID)
		if err == nil && got != "" && got != "127.0.0.1" {
			ip = got
			break
		}
		time.Sleep(2 * time.Second)
	}
	if ip == "" {
		ctx.warn("No IP after 30s — continuing anyway")
		return nil
	}
	ctx.info("Container %d has IP: %s", ctx.job.CTID, ip)

	// Phase 2: Verify DNS resolution works (up to 30s)
	// This catches transient network/DNS outages that would cause
	// install_base_packages to fail downloading packages.
	for i := 0; i < 10; i++ {
		result, err := ctx.engine.cm.Exec(ctx.job.CTID, []string{
			"sh", "-c", "getent hosts deb.debian.org >/dev/null 2>&1 || host deb.debian.org >/dev/null 2>&1 || nslookup deb.debian.org >/dev/null 2>&1",
		})
		if err == nil && result.ExitCode == 0 {
			ctx.info("DNS resolution verified")
			return nil
		}
		if i == 0 {
			ctx.info("Waiting for DNS resolution...")
		}
		time.Sleep(3 * time.Second)
	}

	ctx.warn("DNS resolution not verified after 30s — continuing anyway")
	return nil
}

func stepPushAssets(ctx *installContext) error {
	if ctx.manifest.DirPath == "" {
		ctx.warn("No app directory path set — skipping asset push")
		return nil
	}

	provisionDir := filepath.Join(ctx.manifest.DirPath, "provision")
	if _, err := os.Stat(provisionDir); os.IsNotExist(err) {
		return fmt.Errorf("provision directory not found: %s", provisionDir)
	}

	// 1. Ensure python3 is available in the container
	ctx.info("Verifying python3 is available...")
	if err := ensurePython(ctx.job.CTID, ctx.engine.cm); err != nil {
		return fmt.Errorf("ensuring python3: %w", err)
	}

	// 2. Push the Python SDK into the container
	ctx.info("Pushing Python SDK...")
	if err := pushSDK(ctx.job.CTID, ctx.engine.cm); err != nil {
		return fmt.Errorf("pushing SDK: %w", err)
	}

	// 3. Push inputs and permissions JSON files
	ctx.info("Pushing inputs and permissions...")
	if err := pushInputsJSON(ctx.job.CTID, ctx.engine.cm, ctx.job.Inputs); err != nil {
		return fmt.Errorf("pushing inputs: %w", err)
	}
	if err := pushPermissionsJSON(ctx.job.CTID, ctx.engine.cm, ctx.manifest.Permissions); err != nil {
		return fmt.Errorf("pushing permissions: %w", err)
	}

	// 4. Push provision scripts and assets
	ctx.engine.cm.Exec(ctx.job.CTID, []string{"mkdir", "-p", provisionTargetDir})

	entries, err := os.ReadDir(provisionDir)
	if err != nil {
		return fmt.Errorf("reading provision dir: %w", err)
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		src := filepath.Join(provisionDir, entry.Name())
		dst := provisionTargetDir + "/" + entry.Name()
		ctx.info("Pushing %s -> %s", entry.Name(), dst)
		if err := ctx.engine.cm.Push(ctx.job.CTID, src, dst, "0755"); err != nil {
			return fmt.Errorf("pushing %s: %w", entry.Name(), err)
		}
	}

	// 5. Push templates if they exist
	templatesDir := filepath.Join(ctx.manifest.DirPath, "templates")
	if _, err := os.Stat(templatesDir); err == nil {
		ctx.engine.cm.Exec(ctx.job.CTID, []string{"mkdir", "-p", "/opt/appstore/templates"})
		entries, _ := os.ReadDir(templatesDir)
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			src := filepath.Join(templatesDir, entry.Name())
			dst := "/opt/appstore/templates/" + entry.Name()
			ctx.info("Pushing template %s -> %s", entry.Name(), dst)
			ctx.engine.cm.Push(ctx.job.CTID, src, dst, "0644")
		}
	}

	ctx.info("Assets pushed to container %d", ctx.job.CTID)
	return nil
}

// mergeEnvVars combines manifest and job env vars; job overrides manifest.
func mergeEnvVars(manifest map[string]string, job map[string]string) map[string]string {
	merged := make(map[string]string)
	for k, v := range manifest {
		merged[k] = v
	}
	for k, v := range job {
		merged[k] = v
	}
	return merged
}

func stepProvision(ctx *installContext) error {
	envVars := mergeEnvVars(ctx.manifest.Provisioning.Env, ctx.job.EnvVars)
	cmd := buildProvisionCommand(ctx.manifest.Provisioning.Script, "install", envVars)

	ctx.info("Running provisioning: python3 -m appstore.runner ... install %s",
		filepath.Base(ctx.manifest.Provisioning.Script))

	// Track the last error message from the SDK for inclusion in the error
	var lastError string

	// Stream output line-by-line for real-time log feedback
	result, err := ctx.engine.cm.ExecStream(ctx.job.CTID, cmd, func(line string) {
		parseProvisionLine(ctx, line)
		// Capture error-level messages so we can include them in the Go error
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "@@APPLOG@@") {
			jsonStr := strings.TrimPrefix(trimmed, "@@APPLOG@@")
			if entry, ok := parseAppLog(jsonStr); ok && entry.Level == "error" && entry.Msg != "" {
				lastError = entry.Msg
			}
		}
	})
	if err != nil {
		return fmt.Errorf("executing provision script: %w", err)
	}

	if result.ExitCode != 0 {
		if lastError != "" {
			return fmt.Errorf("provision failed: %s", lastError)
		}
		if result.ExitCode == 2 {
			return fmt.Errorf("provision failed: permission denied (exit 2)")
		}
		return fmt.Errorf("provision script exited with code %d", result.ExitCode)
	}

	ctx.info("Provisioning completed successfully")
	return nil
}

// parseProvisionLine handles a single line of provisioning output in real-time.
func parseProvisionLine(ctx *installContext, line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	if strings.HasPrefix(line, "@@APPLOG@@") {
		jsonStr := strings.TrimPrefix(line, "@@APPLOG@@")
		entry, ok := parseAppLog(jsonStr)
		if !ok {
			ctx.info("[provision] %s", line)
			return
		}
		if entry.Level == "output" {
			if entry.Key != "" {
				if ctx.job.Outputs == nil {
					ctx.job.Outputs = make(map[string]string)
				}
				ctx.job.Outputs[entry.Key] = entry.Value
			}
		} else if entry.Msg != "" {
			ctx.log(entry.Level, "[provision] %s", entry.Msg)
		}
	} else {
		ctx.info("[provision] %s", line)
	}
}

// collectConfigureOutput records a structured output entry emitted by an app's
// configure() run during reconfigure into the install's outputs. Other lines are ignored.
func collectConfigureOutput(inst *Install, line string) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "@@APPLOG@@") {
		return
	}
	entry, ok := parseAppLog(strings.TrimPrefix(line, "@@APPLOG@@"))
	if !ok || entry.Level != "output" || entry.Key == "" {
		return
	}
	if inst.Outputs == nil {
		inst.Outputs = make(map[string]string)
	}
	inst.Outputs[entry.Key] = entry.Value
}

// parseProvisionOutput extracts structured @@APPLOG@@ lines from script output
// and logs them. Non-structured lines are logged as plain info.
func parseProvisionOutput(ctx *installContext, output string) {
	for _, line := range strings.Split(output, "\n") {
		parseProvisionLine(ctx, line)
	}
}

// appLogEntry represents a structured log line from the provisioning SDK.
type appLogEntry struct {
	Level string `json:"level"`
	Msg   string `json:"msg"`
	Key   string `json:"key"`
	Value string `json:"value"`
}

// parseAppLog unmarshals an @@APPLOG@@ JSON payload, properly unescaping
// unicode sequences like \u001b (ESC) that the Python SDK emits.
func parseAppLog(jsonStr string) (appLogEntry, bool) {
	var e appLogEntry
	if err := json.Unmarshal([]byte(jsonStr), &e); err != nil {
		return e, false
	}
	return e, true
}


func stepHealthcheck(ctx *installContext) error {
	// Check if the app's install.py implements healthcheck (always try via runner)
	// The runner will call the healthcheck method — if not overridden, it returns True
	healthcheckPy := filepath.Join(ctx.manifest.DirPath, "provision", filepath.Base(ctx.manifest.Provisioning.Script))
	if _, err := os.Stat(healthcheckPy); os.IsNotExist(err) {
		ctx.info("No provisioning script found — skipping healthcheck")
		return nil
	}

	ctx.info("Running healthcheck...")
	envVars := mergeEnvVars(ctx.manifest.Provisioning.Env, ctx.job.EnvVars)
	cmd := buildProvisionCommand(ctx.manifest.Provisioning.Script, "healthcheck", envVars)
	result, err := ctx.engine.cm.Exec(ctx.job.CTID, cmd)
	if err != nil {
		ctx.warn("Healthcheck error: %v", err)
		return nil // Non-fatal
	}

	parseProvisionOutput(ctx, result.Output)

	if result.ExitCode != 0 {
		ctx.warn("Healthcheck failed (exit %d)", result.ExitCode)
		return nil // Non-fatal
	}

	ctx.info("Healthcheck passed")
	return nil
}

// unresolvedPlaceholder matches any leftover {{...}} template token so it never
// leaks to the UI when its source input/output was blank or undefined.
var unresolvedPlaceholder = regexp.MustCompile(`\{\{[^{}]*\}\}`)

// renderOutputTemplate fills the {{name}} placeholders of a manifest output
// template in one pass: {{ip}}/{{IP}} become the container IP, {{ctid}} the
// container ID and {{key}} an input value. A placeholder with no value becomes empty. Values are inserted
// as-is and never scanned again, so a password such as "a{{b}}c" survives.
func renderOutputTemplate(tmpl, ip string, ctid int, inputs map[string]string) string {
	return unresolvedPlaceholder.ReplaceAllStringFunc(tmpl, func(tok string) string {
		switch name := tok[2 : len(tok)-2]; name {
		case "ip", "IP":
			return ip
		case "ctid", "CTID":
			if ctid > 0 {
				return strconv.Itoa(ctid)
			}
			return ""
		default:
			return inputs[name]
		}
	})
}

func stepCollectOutputs(ctx *installContext) error {
	// Outputs the provision script emitted at runtime (@@APPLOG@@ level=output).
	// These are authoritative — they reflect values observed inside the container
	// (e.g. an auto-generated password) that templates can't know.
	runtime := ctx.job.Outputs
	if runtime == nil {
		runtime = map[string]string{}
	}

	if len(ctx.manifest.Outputs) == 0 && len(runtime) == 0 {
		ctx.info("No outputs defined")
		return nil
	}

	// Try to get container IP for template resolution
	ip, _ := ctx.engine.cm.GetIP(ctx.job.CTID)

	outputs := make(map[string]string)
	for _, out := range ctx.manifest.Outputs {
		// A runtime-emitted value for this key wins over the manifest template.
		if rv, ok := runtime[out.Key]; ok {
			outputs[out.Key] = rv
			ctx.info("Output: %s = (from provision)", out.Label)
			continue
		}
		value := renderOutputTemplate(out.Value, ip, ctx.job.CTID, ctx.job.Inputs)
		outputs[out.Key] = value
		if out.Secret {
			ctx.info("Output: %s = (secret, hidden)", out.Label)
		} else {
			ctx.info("Output: %s = %s", out.Label, value)
		}
	}
	// Preserve runtime-only outputs that aren't declared in the manifest.
	for k, v := range runtime {
		if _, ok := outputs[k]; !ok {
			outputs[k] = v
		}
	}

	ctx.job.Outputs = outputs
	ctx.job.UpdatedAt = time.Now()
	ctx.engine.store.UpdateJob(ctx.job)

	return nil
}

// cleanupCancelledJob handles cleanup when a job is cancelled.
// If a container was allocated, attempt to stop and destroy it.
func (e *Engine) cleanupCancelledJob(ctx *installContext) {
	ctx.finish(StateCancelled, "cancelled by user")
	e.destroyOwnedCT(ctx)
	ctx.info("Job cancelled and cleaned up")
}

// buildTags appends extra semicolon-separated tags to a base tag string.
func buildTags(base, extra string) string {
	if extra == "" {
		return base
	}
	return base + ";" + extra
}

// createTags are the tags a new container gets; a build-beside replacement
// also carries its rebuild's tag until the rebuild is committed.
func (ictx *installContext) createTags() string {
	t := buildTags("appstore;managed", ictx.job.ExtraTags)
	if ictx.buildBeside && ictx.journal != nil && ictx.journal.Marker != "" {
		t = addTag(t, ictx.journal.Marker)
	}
	return t
}
