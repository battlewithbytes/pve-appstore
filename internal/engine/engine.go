// Package engine orchestrates install/uninstall jobs for the PVE App Store.
package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/battlewithbytes/pve-appstore/internal/catalog"
	"github.com/battlewithbytes/pve-appstore/internal/config"
	"github.com/battlewithbytes/pve-appstore/internal/pct"
)

// ErrContainerNotFound is returned when a container no longer exists on the host.
var ErrContainerNotFound = errors.New("container not found")

// ContainerStatusDetail holds detailed runtime information about a container.
type ContainerStatusDetail struct {
	Status  string  `json:"status"`
	Uptime  int64   `json:"uptime"`
	CPU     float64 `json:"cpu"`
	CPUs    int     `json:"cpus"`
	Mem     int64   `json:"mem"`
	MaxMem  int64   `json:"maxmem"`
	Disk    int64   `json:"disk"`
	MaxDisk int64   `json:"maxdisk"`
	NetIn   int64   `json:"netin"`
	NetOut  int64   `json:"netout"`
}

// StorageInfo holds resolved information about a Proxmox storage.
type StorageInfo struct {
	ID         string // Proxmox storage ID (e.g. "media-storage")
	Type       string // Storage type (e.g. "zfspool", "dir", "lvmthin")
	Content    string // Content types (e.g. "rootdir,images")
	Path       string // Resolved filesystem path (empty if not browsable)
	Browsable  bool   // true if the storage has a real filesystem path
	TotalBytes int64  // Total capacity in bytes (from node endpoint)
	UsedBytes  int64  // Used capacity in bytes
	AvailBytes int64  // Available capacity in bytes
}

// BridgeInfo holds information about a Proxmox network bridge.
type BridgeInfo struct {
	Name      string // e.g. "vmbr0"
	CIDR      string // e.g. "192.168.1.221/24" (empty if no IP)
	Gateway   string // e.g. "192.168.1.1"
	Ports     string // physical uplink (e.g. "enp103s0"), empty = internal-only
	Comment   string // user-set comment from Proxmox
	Active    bool
	VLANAware bool   // bridge-vlan-aware flag
	VLANs     string // bridge-vids (e.g. "44" or "2-4094")
}

// ContainerManager abstracts container lifecycle operations.
// API-based operations use context; shell-based operations (Exec, Push) do not.
type ContainerManager interface {
	AllocateCTID(ctx context.Context) (int, error)
	Create(ctx context.Context, opts CreateOptions) error
	Start(ctx context.Context, ctid int) error
	Stop(ctx context.Context, ctid int) error
	Shutdown(ctx context.Context, ctid int, timeout int) error
	Destroy(ctx context.Context, ctid int, keepVolumes ...bool) error
	Status(ctx context.Context, ctid int) (string, error)
	StatusDetail(ctx context.Context, ctid int) (*ContainerStatusDetail, error)
	ResolveTemplate(ctx context.Context, name, storage string) string
	Exec(ctid int, command []string) (*pct.ExecResult, error)
	ExecStream(ctid int, command []string, onLine func(line string)) (*pct.ExecResult, error)
	ExecScript(ctid int, scriptPath string, env map[string]string) (*pct.ExecResult, error)
	Push(ctid int, src, dst, perms string) error
	GetIP(ctid int) (string, error)
	GetConfig(ctx context.Context, ctid int) (map[string]interface{}, error)
	// GetConfigCurrent returns the applied config without pending changes.
	GetConfigCurrent(ctx context.Context, ctid int) (map[string]interface{}, error)
	UpdateConfig(ctx context.Context, ctid int, params url.Values) error
	DetachMountPoints(ctx context.Context, ctid int, indexes []int) error
	// StartMoveVolume submits a reassignment of a mount point volume from one
	// container to another on the same node (PVE move_volume with
	// target-vmid) and returns its task ID without waiting. PVE renames the
	// volume, writes the source config and writes the target config as
	// separate steps, so a failed task does not mean nothing moved, and an
	// error without a task ID does not prove the task was not accepted.
	StartMoveVolume(ctx context.Context, mv VolumeMove) (upid string, err error)
	// WaitTask waits for a PVE task to finish and fails if it did not end OK.
	WaitTask(ctx context.Context, upid string) error
	// TaskStatus reads a PVE task's state. An error means unknown.
	TaskStatus(ctx context.Context, upid string) (*TaskState, error)
	// VolumeIdentity returns the backend identity of a container volume. Only
	// ZFS volumes are supported; others return ErrNoVolumeIdentity.
	VolumeIdentity(ctx context.Context, volumeID string) (*VolumeIdentity, error)
	// FindVolumesByGUID lists a storage's container volumes with this guid,
	// to find a volume whose current name was never recorded. Anything but
	// one match is ambiguous.
	FindVolumesByGUID(ctx context.Context, storage, guid string) ([]VolumeIdentity, error)
	// IsHAManaged reports whether a container is an HA resource. On error the
	// answer is unknown and must be treated as managed.
	IsHAManaged(ctx context.Context, ctid int) (bool, error)
	// ListSnapshots returns a container's snapshot names.
	ListSnapshots(ctx context.Context, ctid int) ([]string, error)
	GetStorageInfo(ctx context.Context, storageID string) (*StorageInfo, error)
	ListStorages(ctx context.Context) ([]StorageInfo, error)
	ListBridges(ctx context.Context) ([]BridgeInfo, error)
	ConfigureDevices(ctid int, devices []DevicePassthrough) error
	MountHostPath(ctid int, mpIndex int, hostPath, containerPath string, readOnly bool) error
	AppendLXCConfig(ctid int, lines []string) error
	ListOSTemplates(ctx context.Context) ([]OSTemplate, error)
	ListPCIDevices(ctx context.Context) ([]PCIDevice, error)
}

// VolumeMove names one volume reassignment between containers. The digests
// are the configs' digests as last read; PVE refuses the move if either
// config has changed since. Empty digests skip that check.
type VolumeMove struct {
	FromCTID   int
	FromKey    string // mpN in the source config
	ToCTID     int
	ToKey      string // mpN in the target config; must be free
	FromDigest string
	ToDigest   string
}

// TaskState is a PVE task's state as last read.
type TaskState struct {
	Running    bool
	ExitStatus string // set once stopped; "OK" on success
}

// Succeeded reports whether the task finished OK.
func (t TaskState) Succeeded() bool { return !t.Running && t.ExitStatus == "OK" }

// VolumeIdentity identifies a volume independently of its name, which PVE
// changes when it reassigns the volume to another container.
type VolumeIdentity struct {
	VolumeID string // storage:volname, as in the container config
	Storage  string
	Dataset  string // ZFS dataset, e.g. fast-pool/subvol-126-disk-1
	GUID     string // ZFS guid property; survives renames
}

// ErrNoVolumeIdentity is returned by VolumeIdentity for a volume whose storage
// has no stable identity the appstore can read.
var ErrNoVolumeIdentity = errors.New("volume identity is not available for this storage")

// PCIDevice represents a PCI device from the Proxmox hardware API.
type PCIDevice struct {
	ID         string // PCI address e.g. "0000:61:00.0"
	Class      string // PCI class e.g. "0x030000"
	Vendor     string // vendor hex ID e.g. "0x10de"
	VendorName string // e.g. "NVIDIA Corporation"
	DeviceName string // e.g. "GA104 [GeForce RTX 3060 Ti]"
}

// OSTemplate represents a downloadable container template from the Proxmox appliance list.
type OSTemplate struct {
	ShortName string `json:"short_name"` // e.g. "debian-12", "alpine-3.22"
	Template  string `json:"template"`   // full filename e.g. "debian-12-standard_12.12-1_amd64.tar.zst"
	Section   string `json:"section"`    // e.g. "system"
}

// MountPointOption defines a mount point for container creation.
type MountPointOption struct {
	Index     int
	Type      string // "volume" or "bind"
	Storage   string // Proxmox storage (e.g. "local-lvm") — volume only
	SizeGB    int    // size for new volume (0 if reattaching existing)
	MountPath string
	VolumeID  string // non-empty when reattaching existing volume
	HostPath  string // host path — bind only
	ReadOnly  bool
	SharedHostPath bool // bind only — skip chown to container UID
}

// CreateOptions defines the parameters for creating a new container.
type CreateOptions struct {
	CTID         int
	OSTemplate   string
	Storage      string
	RootFSSize   int // GB
	Cores        int
	MemoryMB     int
	Bridge       string
	HWAddr       string // MAC address to preserve across recreates
	Hostname     string
	IPAddress    string
	Unprivileged bool
	Pool         string
	Features     []string
	OnBoot       bool
	Tags         string
	MountPoints  []MountPointOption
}

// gpuProfiles maps GPU profile names to device passthrough configurations.
var gpuProfiles = map[string][]DevicePassthrough{
	"dri-render": {{Path: "/dev/dri/renderD128", GID: 44, Mode: "0666"}},
	"nvidia-basic": {
		{Path: "/dev/nvidia0"},
		{Path: "/dev/nvidiactl"},
		{Path: "/dev/nvidia-uvm"},
	},
}

// Engine manages the job lifecycle.
type Engine struct {
	cfg     *config.Config
	catalog *catalog.Catalog
	store   *Store
	cm      ContainerManager
	mu      sync.Mutex
	ctidMu  sync.Mutex // serializes CTID allocation → container creation
	cancels map[string]context.CancelFunc

	opMu sync.Mutex        // guards ops
	ops  map[string]string // reserved install/stack keys -> holder (see reserve)
}

// New creates a new Engine, opening the SQLite database.
func New(cfg *config.Config, cat *catalog.Catalog, dataDir string, cm ContainerManager) (*Engine, error) {
	dbPath := filepath.Join(dataDir, "jobs.db")
	store, err := NewStore(dbPath)
	if err != nil {
		return nil, fmt.Errorf("opening job store: %w", err)
	}

	e := &Engine{
		cfg:     cfg,
		catalog: cat,
		store:   store,
		cm:      cm,
		cancels: make(map[string]context.CancelFunc),
	}

	// Recover orphaned jobs from previous run and clean up their containers
	if orphans, err := store.RecoverOrphanedJobs(); err != nil {
		fmt.Printf("  engine:  warning: orphan recovery failed: %v\n", err)
	} else if len(orphans) > 0 {
		fmt.Printf("  engine:  recovered %d orphaned job(s) from previous run\n", len(orphans))
		if cm != nil {
			for _, o := range orphans {
				e.recoverOrphan(o)
			}
		}
	}

	return e, nil
}

// recoverOrphan reconciles one job that was running when the service stopped.
// Only a container the job recorded as created is destroyed; an unknown or
// unconfirmed one is reported and left alone. For rebuilds, the install or
// stack is marked as error when its recorded container no longer exists.
func (e *Engine) recoverOrphan(o *Job) {
	logf := func(level, msg string, args ...interface{}) {
		m := fmt.Sprintf(msg, args...)
		fmt.Printf("  engine:  job %s: %s\n", o.ID, m)
		_ = e.store.AppendLog(&LogEntry{JobID: o.ID, Timestamp: time.Now(), Level: level, Message: m})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	switch {
	case o.CreatedCTID > 0:
		logf("warn", "Destroying container %d created by this interrupted job", o.CreatedCTID)
		_ = e.cm.Stop(ctx, o.CreatedCTID)
		if err := e.destroyWithRetry(ctx, o.CreatedCTID, func(f string, a ...interface{}) { logf("warn", f, a...) }); err != nil {
			logf("error", "Failed to destroy container %d: %v", o.CreatedCTID, err)
		}
	case o.CreatedCTID < 0 && o.CTID > 0:
		logf("warn", "Job predates ownership tracking; not destroying CT %d. Check it by hand.", o.CTID)
	case o.CTID > 0 && o.Type != JobTypeUninstall:
		logf("warn", "CT %d was allocated but never confirmed created by this job; not destroying it. Check it by hand.", o.CTID)
	}

	if o.Type != JobTypeUpdate && o.Type != JobTypeEdit {
		return
	}
	gone := func(ctid int) bool {
		if ctid <= 0 {
			return true
		}
		_, err := e.cm.Status(ctx, ctid)
		return err != nil && isContainerGone(err)
	}
	if o.InstallID != "" {
		if inst, err := e.store.GetInstall(o.InstallID); err == nil && inst.Status != "uninstalled" && gone(inst.CTID) {
			inst.CTID = 0
			inst.Status = "error"
			if err := e.store.UpdateInstall(inst); err != nil {
				logf("error", "Could not mark install %s as error: %v", inst.ID, err)
			} else {
				logf("warn", "Install %s has no container after the interrupted rebuild; marked as error", inst.ID)
			}
		}
	}
	if o.StackID != "" {
		if st, err := e.store.GetStack(o.StackID); err == nil && st.Status != "uninstalled" && gone(st.CTID) {
			st.CTID = 0
			st.Status = "error"
			if err := e.store.UpdateStack(st); err != nil {
				logf("error", "Could not mark stack %s as error: %v", st.ID, err)
			} else {
				logf("warn", "Stack %s has no container after the interrupted rebuild; marked as error", st.ID)
			}
		}
	}
}

// CancelJob cancels a running job by ID.
// It cancels the context and, if the job has created a container, stops that
// container to interrupt any running pct exec. A container the job did not
// create (for example the install's existing container during a rebuild) is
// never touched here.
func (e *Engine) CancelJob(jobID string) error {
	e.mu.Lock()
	cancel, ok := e.cancels[jobID]
	e.mu.Unlock()
	if !ok {
		return fmt.Errorf("job %q is not running", jobID)
	}
	cancel()

	job, err := e.store.GetJob(jobID)
	if err == nil && job.CreatedCTID > 0 {
		go func() {
			// Use independent context: cancellation cleanup must complete even if caller disconnects
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cleanCancel()
			_ = e.cm.Stop(cleanCtx, job.CreatedCTID)
		}()
	}

	return nil
}

// StartContainer starts a stopped container for an existing install.
func (e *Engine) StartContainer(installID string) error {
	release, err := e.reserve("start", installKey(installID))
	if err != nil {
		return err
	}
	defer release()
	inst, err := e.store.GetInstall(installID)
	if err != nil {
		return fmt.Errorf("install %q not found", installID)
	}
	if inst.Status == "uninstalled" || inst.CTID == 0 {
		return fmt.Errorf("install %q has no active container", installID)
	}
	return e.cm.Start(context.Background(), inst.CTID)
}

// StopContainer gracefully stops a container for an existing install.
func (e *Engine) StopContainer(installID string) error {
	release, err := e.reserve("stop", installKey(installID))
	if err != nil {
		return err
	}
	defer release()
	inst, err := e.store.GetInstall(installID)
	if err != nil {
		return fmt.Errorf("install %q not found", installID)
	}
	if inst.Status == "uninstalled" || inst.CTID == 0 {
		return fmt.Errorf("install %q has no active container", installID)
	}
	return e.cm.Shutdown(context.Background(), inst.CTID, 30)
}

// RestartContainer stops then starts a container for an existing install.
func (e *Engine) RestartContainer(ctx context.Context, installID string) error {
	release, err := e.reserve("restart", installKey(installID))
	if err != nil {
		return err
	}
	defer release()
	inst, err := e.store.GetInstall(installID)
	if err != nil {
		return fmt.Errorf("install %q not found", installID)
	}
	if inst.Status == "uninstalled" || inst.CTID == 0 {
		return fmt.Errorf("install %q has no active container", installID)
	}
	if err := e.cm.Shutdown(ctx, inst.CTID, 30); err != nil {
		// Fallback to force stop
		_ = e.cm.Stop(ctx, inst.CTID)
	}
	time.Sleep(2 * time.Second)
	return e.cm.Start(ctx, inst.CTID)
}

// Close closes the engine's resources.
func (e *Engine) Close() error {
	return e.store.Close()
}

// ErrDuplicate is returned when an install is blocked by an existing install or active job.
type ErrDuplicate struct {
	Message   string
	InstallID string // non-empty if blocked by existing install
	JobID     string // non-empty if blocked by active job
}

func (e *ErrDuplicate) Error() string { return e.Message }

// HasActiveInstallForApp checks if the given app has a non-uninstalled install.
func (e *Engine) HasActiveInstallForApp(appID string) (*Install, bool) {
	return e.store.HasActiveInstallForApp(appID)
}

// HasActiveDevInstallForApp checks if the given app has a non-uninstalled install
// that was installed from a developer source.
func (e *Engine) HasActiveDevInstallForApp(appID string) (*Install, bool) {
	return e.store.HasActiveDevInstallForApp(appID)
}

// HasActiveJobForApp checks if the given app has a non-terminal install job.
func (e *Engine) HasActiveJobForApp(appID string) (*Job, bool) {
	return e.store.HasActiveJobForApp(appID)
}

// SetGitHubState stores a key-value pair for GitHub integration.
func (e *Engine) SetGitHubState(key, value string) error {
	return e.store.SetGitHubState(key, value)
}

// GetGitHubState retrieves a value for GitHub integration.
func (e *Engine) GetGitHubState(key string) (string, error) {
	return e.store.GetGitHubState(key)
}

// DeleteGitHubState removes a key from GitHub state.
func (e *Engine) DeleteGitHubState(key string) error {
	return e.store.DeleteGitHubState(key)
}

// StartInstall creates a new install job and runs it asynchronously.
func (e *Engine) StartInstall(req InstallRequest) (*Job, error) {
	// Look up the app
	app, ok := e.catalog.Get(req.AppID)
	if !ok {
		return nil, fmt.Errorf("app %q not found in catalog", req.AppID)
	}

	if job, exists := e.store.HasActiveJobForApp(req.AppID); exists {
		return nil, &ErrDuplicate{
			Message: fmt.Sprintf("app %q already has an active install job (state: %s)", req.AppID, job.State),
			JobID:   job.ID,
		}
	}

	// Prevent duplicate installs — unless replace_existing is set, in which case
	// the existing install is reserved now and only destroyed once the new
	// request has passed every side-effect-free check.
	var existing *Install
	if inst, exists := e.store.HasActiveInstallForApp(req.AppID); exists {
		if !req.ReplaceExisting {
			return nil, &ErrDuplicate{
				Message:   fmt.Sprintf("app %q is already installed (CTID %d, status: %s)", req.AppID, inst.CTID, inst.Status),
				InstallID: inst.ID,
			}
		}
		// Replacing destroys the existing container. Until volumes can be handed
		// to the new container, any managed volume means refusing, whether or not
		// the caller asked to keep it.
		if err := refuseManagedVolumes("replace "+inst.AppName, inst.MountPoints); err != nil {
			return nil, err
		}
		if !req.AcknowledgeDataLoss {
			return nil, &ErrRefused{Reason: fmt.Sprintf(
				"replacing %s destroys its container (CT %d) and all of its managed volumes; "+
					"resend with acknowledge_data_loss=true to confirm", inst.AppName, inst.CTID)}
		}
		release, err := e.reserve("replace", installKey(inst.ID))
		if err != nil {
			return nil, err
		}
		defer release()
		// Re-read under the reservation: the install may have changed meanwhile.
		cur, err := e.store.GetInstall(inst.ID)
		if err != nil || cur.Status == "uninstalled" {
			return nil, fmt.Errorf("install %q changed while preparing the replacement; retry", inst.ID)
		}
		existing = cur
	}

	// Validate common request inputs (hostname, bridge, IP, MAC, env vars, devices)
	if err := validateCommonInputs(req.Hostname, req.Bridge, req.IPAddress, req.MACAddress, req.EnvVars, req.Devices); err != nil {
		return nil, err
	}
	if app.LXC.Defaults.RequireStaticIP && req.IPAddress == "" {
		return nil, fmt.Errorf("app %q requires a static IP address", req.AppID)
	}
	if err := ValidateTags(req.ExtraTags); err != nil {
		return nil, err
	}
	// Validate bind mount paths
	for _, hp := range req.BindMounts {
		if err := ValidateBindMountPath(hp); err != nil {
			return nil, err
		}
	}
	for _, em := range req.ExtraMounts {
		if err := ValidateBindMountPath(em.HostPath); err != nil {
			return nil, err
		}
	}

	// Apply defaults from config, then from manifest, then from request
	storage := e.cfg.Storages[0]
	if req.Storage != "" {
		storage = req.Storage
	}
	bridge := e.cfg.Bridges[0]
	if req.Bridge != "" {
		bridge = req.Bridge
	}
	cores := e.cfg.Defaults.Cores
	if app.LXC.Defaults.Cores > 0 {
		cores = app.LXC.Defaults.Cores
	}
	if req.Cores > 0 {
		cores = req.Cores
	}
	memoryMB := e.cfg.Defaults.MemoryMB
	if app.LXC.Defaults.MemoryMB > 0 {
		memoryMB = app.LXC.Defaults.MemoryMB
	}
	if req.MemoryMB > 0 {
		memoryMB = req.MemoryMB
	}
	diskGB := e.cfg.Defaults.DiskGB
	if app.LXC.Defaults.DiskGB > 0 {
		diskGB = app.LXC.Defaults.DiskGB
	}
	if req.DiskGB > 0 {
		diskGB = req.DiskGB
	}

	// Hostname defaults to app ID
	hostname := req.Hostname
	if hostname == "" {
		hostname = req.AppID
	}
	// OnBoot/Unprivileged: request overrides manifest defaults
	onboot := app.LXC.Defaults.OnBoot
	if req.OnBoot != nil {
		onboot = *req.OnBoot
	}
	unprivileged := app.LXC.Defaults.Unprivileged
	if req.Unprivileged != nil {
		unprivileged = *req.Unprivileged
	}

	// Merge manifest input defaults into request inputs so the script
	// always receives every declared input key even if the frontend omitted it.
	inputs := make(map[string]string)
	for _, inp := range app.Inputs {
		if inp.Default != nil {
			inputs[inp.Key] = fmt.Sprintf("%v", inp.Default)
		}
	}
	for k, v := range req.Inputs {
		inputs[k] = v
	}

	now := time.Now()
	job := &Job{
		ID:           generateID(),
		Type:         JobTypeInstall,
		State:        StateQueued,
		AppID:        req.AppID,
		AppName:      app.Name,
		Node:         e.cfg.NodeName,
		Pool:         e.cfg.Pool,
		Storage:      storage,
		Bridge:       bridge,
		Cores:        cores,
		MemoryMB:     memoryMB,
		DiskGB:       diskGB,
		Hostname:     hostname,
		IPAddress:    req.IPAddress,
		MACAddress:   strings.ToUpper(req.MACAddress),
		OnBoot:       onboot,
		Unprivileged: unprivileged,
		ExtraTags:    req.ExtraTags,
		CPUPin:       req.CPUPin,
		AppSource:    app.Source,
		Inputs:       inputs,
		Outputs:      make(map[string]string),
		Devices:      nil, // Devices are now determined from GPUProfile, not directly from request
		EnvVars:      req.EnvVars,
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	// Resolve GPU devices and mount points
	devices, err := resolveGPUDevices(req, app, e.cfg)
	if err != nil {
		return nil, err
	}
	job.Devices = devices
	if len(job.Devices) > 0 && e.cfg.GPU.Policy == config.GPUPolicyAllowlist {
		job.Devices = filterAllowedDevices(job.Devices, e.cfg.GPU.AllowedDevices)
	}

	job.MountPoints = buildMountPoints(app, req, nil)

	if err := e.store.CreateJob(job); err != nil {
		return nil, fmt.Errorf("creating job: %w", err)
	}

	if existing != nil {
		ictx := &installContext{ctx: context.Background(), engine: e, job: job, manifest: app}
		ictx.info("Replacing existing install %s (CT %d): checking the new request first", existing.ID, existing.CTID)
		if !e.runPipeline(ictx, preflightSteps) {
			return nil, fmt.Errorf("replacement request rejected, existing install left untouched: %s", job.Error)
		}
		if err := e.syncUninstall(existing); err != nil {
			ictx.log("error", "Removing the existing install failed: %v", err)
			ictx.finish(StateFailed, fmt.Sprintf("replacing existing install: %v", err))
			return nil, fmt.Errorf("replacing existing install: %w", err)
		}
		ictx.info("Existing install %s removed", existing.ID)
	}

	snap := job.snapshot() // taken before the goroutine starts mutating job
	e.launch(job, nil, func(ctx context.Context) { e.runInstall(ctx, job) })

	return snap, nil
}

// resolveGPUDevices determines GPU devices from the request profile or manifest profiles.
func resolveGPUDevices(req InstallRequest, app *catalog.AppManifest, cfg *config.Config) ([]DevicePassthrough, error) {
	if cfg.GPU.Policy == config.GPUPolicyNone {
		return nil, nil
	}
	if req.GPUProfile != "" {
		devs, ok := gpuProfiles[req.GPUProfile]
		if !ok {
			return nil, fmt.Errorf("invalid GPU profile requested: %s", req.GPUProfile)
		}
		available, missing := validateGPUDevices(devs)
		if len(missing) > 0 && app.GPU.Required {
			return nil, fmt.Errorf("GPU profile %q requires device(s) not found on host: %s", req.GPUProfile, strings.Join(missing, ", "))
		}
		return available, nil
	}
	if len(app.GPU.Profiles) > 0 {
		for _, profile := range app.GPU.Profiles {
			if devs, ok := gpuProfiles[profile]; ok {
				available, missing := validateGPUDevices(devs)
				if len(missing) > 0 && app.GPU.Required {
					return nil, fmt.Errorf("GPU required but device(s) not found on host: %s", strings.Join(missing, ", "))
				}
				return available, nil
			}
		}
	}
	return nil, nil
}

// buildMountPoints assembles mount points from manifest volumes, bind mount
// overrides, extra mounts, and preserved volumes from a replaced install.
func buildMountPoints(app *catalog.AppManifest, req InstallRequest, preserved []MountPoint) []MountPoint {
	var mps []MountPoint
	mpIndex := 0
	for _, vol := range app.Volumes {
		volType := vol.Type
		if volType == "" {
			volType = "volume"
		}
		mp := MountPoint{
			Index:          mpIndex,
			Name:           vol.Name,
			Type:           volType,
			MountPath:      vol.MountPath,
			SizeGB:         vol.SizeGB,
			ReadOnly:       vol.ReadOnly,
			SharedHostPath: vol.SharedHostPath,
		}
		if volType == "volume" {
			if hp, ok := req.BindMounts[vol.Name]; ok && hp != "" {
				mp.Type = "bind"
				mp.HostPath = hp
				mp.SizeGB = 0
				mp.Storage = ""
			} else if vs, ok := req.VolumeStorages[vol.Name]; ok && vs != "" {
				mp.Storage = vs
			}
		}
		if volType == "bind" {
			if hp, ok := req.BindMounts[vol.Name]; ok {
				mp.HostPath = hp
			} else if vol.DefaultHostPath != "" {
				mp.HostPath = vol.DefaultHostPath
			}
			if !vol.Required && mp.HostPath == "" {
				continue
			}
		}
		mps = append(mps, mp)
		mpIndex++
	}
	for _, em := range req.ExtraMounts {
		if em.HostPath == "" || em.MountPath == "" {
			continue
		}
		mps = append(mps, MountPoint{
			Index:     mpIndex,
			Name:      fmt.Sprintf("extra-%d", mpIndex),
			Type:      "bind",
			MountPath: em.MountPath,
			HostPath:  em.HostPath,
			ReadOnly:  em.ReadOnly,
		})
		mpIndex++
	}
	// Carry forward preserved volume IDs from a replaced install
	if len(preserved) > 0 {
		pm := make(map[string]MountPoint, len(preserved))
		for _, mp := range preserved {
			pm[mp.Name] = mp
		}
		for i := range mps {
			if mps[i].Type == "volume" {
				if old, ok := pm[mps[i].Name]; ok && old.VolumeID != "" {
					mps[i].VolumeID = old.VolumeID
				}
			}
		}
	}
	return mps
}

// PurgeInstall deletes an "uninstalled" install record from the database.
// Only works on installs with status "uninstalled" (container already destroyed).
func (e *Engine) PurgeInstall(installID string) error {
	inst, err := e.store.GetInstall(installID)
	if err != nil {
		return fmt.Errorf("install %q not found", installID)
	}
	if inst.Status != "uninstalled" {
		return fmt.Errorf("can only purge uninstalled records (status is %q)", inst.Status)
	}
	return e.store.DeleteInstall(inst.ID)
}

// syncUninstall stops and destroys an existing install synchronously, deleting
// its managed volumes with it, then removes the install record. Used by the
// replace_existing flow; the caller holds the install's reservation and has the
// caller's acknowledgement that the data goes.
func (e *Engine) syncUninstall(inst *Install) error {
	bgCtx := context.Background()
	if inst.CTID > 0 {
		vols, gone, err := e.liveManagedVolumes(bgCtx, inst.CTID)
		if err != nil {
			return err
		}
		if len(vols) > 0 {
			return &ErrRefused{Reason: fmt.Sprintf(
				"CT %d has managed volume(s) %s that would be deleted with it; refusing to replace it",
				inst.CTID, strings.Join(vols, ", "))}
		}
		if gone {
			inst.CTID = 0
		}
	}
	if inst.CTID > 0 {
		if err := e.cm.Stop(bgCtx, inst.CTID); err != nil && !isContainerGone(err) {
			fmt.Fprintf(os.Stderr, "syncUninstall: stop CTID %d: %v\n", inst.CTID, err)
		}
		noop := func(string, ...interface{}) {}
		if err := e.destroyWithRetry(bgCtx, inst.CTID, noop); err != nil {
			return fmt.Errorf("destroy CTID %d: %w", inst.CTID, err)
		}
	}
	if err := e.store.DeleteInstall(inst.ID); err != nil {
		return fmt.Errorf("deleting install record %s: %w", inst.ID, err)
	}
	return nil
}

// Uninstall stops and destroys an install's container and removes the install
// record. Managed volumes are destroyed with the container: keeping them is
// refused because Proxmox frees detached volumes on destroy.
func (e *Engine) Uninstall(installID string, keepVolumeNames []string, deleteBindPaths []string) (*Job, error) {
	release, err := e.reserve("uninstall", installKey(installID))
	if err != nil {
		return nil, err
	}
	launched := false
	defer func() {
		if !launched {
			release()
		}
	}()

	inst, err := e.store.GetInstall(installID)
	if err != nil {
		return nil, fmt.Errorf("install %q not found", installID)
	}

	var keepManaged []MountPoint
	for _, mp := range inst.MountPoints {
		for _, name := range keepVolumeNames {
			if mp.Type == "volume" && mp.Name == name {
				keepManaged = append(keepManaged, mp)
			}
		}
	}
	if err := refuseManagedVolumes("keep volumes on uninstall", keepManaged); err != nil {
		return nil, err
	}

	// Validate deleteBindPaths — only allow paths that are actual bind mount host paths on this install
	validBindPaths := make(map[string]bool)
	for _, mp := range inst.MountPoints {
		if mp.Type == "bind" && mp.HostPath != "" {
			validBindPaths[mp.HostPath] = true
		}
	}
	for _, p := range deleteBindPaths {
		if !validBindPaths[p] {
			return nil, fmt.Errorf("path %q is not a bind mount host path on this install", p)
		}
	}

	now := time.Now()
	job := &Job{
		ID:          generateID(),
		Type:        JobTypeUninstall,
		State:       StateQueued,
		AppID:       inst.AppID,
		AppName:     inst.AppName,
		CTID:        inst.CTID,
		InstallID:   inst.ID,
		Node:        inst.Node,
		Pool:        inst.Pool,
		CreatedAt:   now,
		UpdatedAt:   now,
	}

	if err := e.store.CreateJob(job); err != nil {
		return nil, fmt.Errorf("creating uninstall job: %w", err)
	}
	e.rebind("uninstall", job.ID, installKey(installID))

	snap := job.snapshot() // taken before the goroutine starts mutating job
	launched = true
	go func() {
		defer release()
		e.runUninstall(job, inst, deleteBindPaths)
	}()

	return snap, nil
}

func (e *Engine) runUninstall(job *Job, inst *Install, deleteBindPaths []string) {
	ctx := &installContext{ctx: context.Background(), engine: e, job: job}
	deleteBindSet := make(map[string]bool, len(deleteBindPaths))
	for _, p := range deleteBindPaths {
		deleteBindSet[p] = true
	}

	ctx.info("Starting uninstall of %s (CTID %d)", inst.AppName, inst.CTID)

	bgCtx := context.Background()
	ctGone := inst.CTID <= 0 // no valid container to destroy (e.g. failed edit)

	if ctGone {
		ctx.info("No valid container (CTID %d) — skipping Proxmox cleanup", inst.CTID)
	}

	if !ctGone {
		ctx.transition("stopping")
		ctx.info("Stopping container %d...", inst.CTID)

		// Force stop — no need for graceful shutdown during uninstall
		if err := e.cm.Stop(bgCtx, inst.CTID); err != nil {
			if isContainerGone(err) {
				ctx.info("Container %d already removed — skipping destroy", inst.CTID)
				ctGone = true
			} else {
				ctx.warn("Force stop error: %v", err)
			}
		}
	}

	if !ctGone {
		ctx.transition("destroying")
		ctx.info("Destroying container %d and its managed volumes...", inst.CTID)
		if err := e.destroyWithRetry(bgCtx, inst.CTID, ctx.warn); err != nil {
			ctx.log("error", "Failed to destroy container after retries: %v", err)
			ctx.finish(StateFailed, fmt.Sprintf("destroy: %v", err))
			return
		}
	}

	// Delete bind mount host directories that the user chose to remove
	if len(deleteBindSet) > 0 {
		ctx.transition("cleaning_bind_mounts")
		for _, mp := range inst.MountPoints {
			if mp.Type == "bind" && deleteBindSet[mp.HostPath] {
				ctx.info("Deleting bind mount directory: %s (%s)", mp.Name, mp.HostPath)
				if err := pct.RemoveAll(mp.HostPath); err != nil {
					ctx.warn("Failed to delete %s: %v", mp.HostPath, err)
				} else {
					ctx.info("Deleted %s", mp.HostPath)
				}
			}
		}
	}

	if err := e.store.DeleteInstall(inst.ID); err != nil {
		ctx.log("error", "Container removed but deleting the install record failed: %v", err)
		ctx.finish(StateFailed, fmt.Sprintf("delete install record: %v", err))
		return
	}

	ctx.transition(StateCompleted)
	now := time.Now()
	job.CompletedAt = &now
	if err := e.store.UpdateJob(job); err != nil {
		fmt.Printf("  engine:  error: saving job %s: %v\n", job.ID, err)
	}
	ctx.info("Uninstall complete. Container %d destroyed.", inst.CTID)
}

// ClearJobs deletes all terminal (completed/failed/cancelled) jobs and their logs.
func (e *Engine) ClearJobs() (int64, error) {
	return e.store.ClearTerminalJobs()
}

// GetJob returns a job by ID.
func (e *Engine) GetJob(id string) (*Job, error) {
	return e.store.GetJob(id)
}

// ListJobs returns all jobs.
func (e *Engine) ListJobs() ([]*Job, error) {
	return e.store.ListJobs()
}

// GetLogs returns all logs for a job.
func (e *Engine) GetLogs(jobID string) ([]*LogEntry, error) {
	return e.store.GetLogs(jobID)
}

// GetLogsSince returns logs after a given cursor.
func (e *Engine) GetLogsSince(jobID string, afterID int) ([]*LogEntry, int, error) {
	return e.store.GetLogsSince(jobID, afterID)
}

// InstallDetail combines stored install data with live container status.
type InstallDetail struct {
	Install
	IP              string                `json:"ip,omitempty"`
	Live            *ContainerStatusDetail `json:"live,omitempty"`
	CatalogVersion  string                `json:"catalog_version,omitempty"`
	UpdateAvailable bool                  `json:"update_available"`
}

// GetInstall returns a single install by ID.
func (e *Engine) GetInstall(id string) (*Install, error) {
	return e.store.GetInstall(id)
}

// GetInstallDetail returns an install enriched with live data.
func (e *Engine) GetInstallDetail(id string) (*InstallDetail, error) {
	inst, err := e.store.GetInstall(id)
	if err != nil {
		return nil, err
	}

	detail := &InstallDetail{Install: *inst}

	// Only fetch live data for active installs (not uninstalled/destroyed)
	if inst.Status != "uninstalled" && inst.Status != "destroyed" && inst.CTID > 0 {
		ctx := context.Background()

		// Fetch live status
		sd, err := e.cm.StatusDetail(ctx, inst.CTID)
		if err != nil {
			if errors.Is(err, ErrContainerNotFound) {
				detail.Status = "destroyed"
				_ = e.store.UpdateInstallStatus(id, "destroyed")
			}
		} else {
			detail.Live = sd
			detail.Status = sd.Status
			if ip, err := e.cm.GetIP(inst.CTID); err == nil && ip != "" {
				detail.IP = ip
			}
		}
	}

	// Check catalog version — only flag updates from official sources, not dev overlays
	if app, ok := e.catalog.Get(inst.AppID); ok && app.Source != "developer" {
		detail.CatalogVersion = app.Version
		if inst.AppVersion != "" && isNewerVersion(app.Version, inst.AppVersion) {
			detail.UpdateAvailable = true
		}
	}

	return detail, nil
}

// ListInstalls returns all installations.
func (e *Engine) ListInstalls() ([]*Install, error) {
	return e.store.ListInstalls()
}

// InstallListItem extends Install with lightweight live data for the list view.
type InstallListItem struct {
	Install
	IP              string                 `json:"ip,omitempty"`
	Uptime          int64                  `json:"uptime"`
	Live            *ContainerStatusDetail `json:"live,omitempty"`
	CatalogVersion  string                 `json:"catalog_version,omitempty"`
	UpdateAvailable bool                   `json:"update_available,omitempty"`
}

// ListInstallsLive returns all installations with live status refreshed from Proxmox.
func (e *Engine) ListInstallsLive() ([]*Install, error) {
	installs, err := e.store.ListInstalls()
	if err != nil {
		return nil, err
	}

	ctx := context.Background()
	for _, inst := range installs {
		if inst.Status == "uninstalled" || inst.CTID == 0 {
			continue
		}
		if status, err := e.cm.Status(ctx, inst.CTID); err == nil {
			inst.Status = status
		}
	}

	return installs, nil
}

// ListInstallsEnriched returns all installations with IP and uptime from Proxmox.
// Live data is fetched concurrently across all active installs.
func (e *Engine) ListInstallsEnriched() ([]*InstallListItem, error) {
	installs, err := e.store.ListInstalls()
	if err != nil {
		return nil, err
	}

	ctx := context.Background()
	items := make([]*InstallListItem, len(installs))
	var wg sync.WaitGroup

	for i, inst := range installs {
		items[i] = &InstallListItem{Install: *inst}

		// Catalog version check is local — only flag updates from official sources, not dev overlays
		if app, ok := e.catalog.Get(inst.AppID); ok && app.Source != "developer" {
			items[i].CatalogVersion = app.Version
			if inst.AppVersion != "" && isNewerVersion(app.Version, inst.AppVersion) {
				items[i].UpdateAvailable = true
			}
		}

		if inst.Status == "uninstalled" || inst.Status == "destroyed" || inst.CTID == 0 {
			continue
		}

		wg.Add(1)
		go func(item *InstallListItem, instID string, ctid int) {
			defer wg.Done()
			sd, err := e.cm.StatusDetail(ctx, ctid)
			if err != nil {
				if errors.Is(err, ErrContainerNotFound) {
					item.Status = "destroyed"
					_ = e.store.UpdateInstallStatus(instID, "destroyed")
				}
				return
			}
			item.Status = sd.Status
			item.Uptime = sd.Uptime
			item.Live = sd
			if ip, err := e.cm.GetIP(ctid); err == nil && ip != "" {
				item.IP = ip
			}
		}(items[i], inst.ID, inst.CTID)
	}

	wg.Wait()
	return items, nil
}

// Reinstall recreates a container for an uninstalled install from its record.
// Records with preserved managed volumes are refused: the volumes were freed when
// the old container was destroyed, and the recorded volume ID may now name
// another container's data after the CTID was reused.
func (e *Engine) Reinstall(installID string, req ReinstallRequest) (*Job, error) {
	release, err := e.reserve("reinstall", installKey(installID))
	if err != nil {
		return nil, err
	}
	launched := false
	defer func() {
		if !launched {
			release()
		}
	}()

	inst, err := e.store.GetInstall(installID)
	if err != nil {
		return nil, fmt.Errorf("install %q not found", installID)
	}
	if inst.Status != "uninstalled" {
		return nil, fmt.Errorf("install %q is not uninstalled (status: %s)", installID, inst.Status)
	}
	if len(inst.MountPoints) == 0 {
		return nil, fmt.Errorf("install %q has no preserved volumes to reattach", installID)
	}
	if names := managedVolumeNames(inst.MountPoints); len(names) > 0 {
		return nil, &ErrRefused{Reason: fmt.Sprintf(
			"refusing to reinstall %s: the recorded volume(s) %s cannot be verified. The appstore's "+
				"\"keep volumes\" never preserved managed volumes (Proxmox freed them with the old "+
				"container), and after a container ID is reused the recorded volume ID can name another "+
				"container's data. Purge this record and install fresh",
			inst.AppName, strings.Join(names, ", "))}
	}

	app, ok := e.catalog.Get(inst.AppID)
	if !ok {
		return nil, fmt.Errorf("app %q not found in catalog", inst.AppID)
	}

	storage := inst.Storage
	if req.Storage != "" {
		storage = req.Storage
	}
	bridge := inst.Bridge
	if req.Bridge != "" {
		bridge = req.Bridge
	}
	cores := inst.Cores
	if req.Cores > 0 {
		cores = req.Cores
	}
	memoryMB := inst.MemoryMB
	if req.MemoryMB > 0 {
		memoryMB = req.MemoryMB
	}
	diskGB := inst.DiskGB
	if req.DiskGB > 0 {
		diskGB = req.DiskGB
	}

	inputs := make(map[string]string, len(inst.Inputs)+len(req.Inputs))
	for k, v := range inst.Inputs {
		inputs[k] = v
	}
	for k, v := range req.Inputs {
		inputs[k] = v
	}
	for _, input := range app.Inputs {
		if _, exists := inputs[input.Key]; !exists && input.Default != nil {
			inputs[input.Key] = fmt.Sprintf("%v", input.Default)
		}
	}

	now := time.Now()
	job := &Job{
		ID:          generateID(),
		Type:        JobTypeReinstall,
		State:       StateQueued,
		AppID:       inst.AppID,
		AppName:     inst.AppName,
		AppSource:   app.Source,
		InstallID:   inst.ID,
		Node:        e.cfg.NodeName,
		Pool:        inst.Pool,
		Storage:     storage,
		Bridge:      bridge,
		Cores:       cores,
		MemoryMB:    memoryMB,
		DiskGB:      diskGB,
		Hostname:    inst.Hostname,
		IPAddress:   inst.IPAddress,
		MACAddress:  inst.MACAddress,
		OnBoot:      inst.OnBoot,
		Unprivileged: inst.Unprivileged,
		Inputs:      inputs,
		Outputs:     make(map[string]string),
		MountPoints: inst.MountPoints,
		Devices:     inst.Devices,
		EnvVars:     inst.EnvVars,
		CPUPin:      inst.CPUPin,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := validateInputs(app, job.Inputs); err != nil {
		return nil, err
	}

	if err := e.store.CreateJob(job); err != nil {
		return nil, fmt.Errorf("creating reinstall job: %w", err)
	}
	e.rebind("reinstall", job.ID, installKey(installID))

	snap := job.snapshot() // taken before the goroutine starts mutating job
	launched = true
	e.launch(job, release, func(ctx context.Context) {
		e.runReinstall(ctx, job, inst, app)
	})
	return snap, nil
}

func (e *Engine) runReinstall(bg context.Context, job *Job, inst *Install, app *catalog.AppManifest) {
	ictx := &installContext{ctx: bg, engine: e, job: job, manifest: app, hwAddr: job.MACAddress}
	ictx.info("Starting reinstall of %s", app.Name)
	if !e.runPipeline(ictx, installSteps) {
		return
	}
	e.commitRebuild(ictx, inst, app)
	ictx.info("Reinstall complete! Container %d is running.", job.CTID)
}

// Update creates a new container for an active install using the latest catalog version.
// Unlike Reinstall (which requires uninstalled status), Update works on
// running/stopped installs and destroys the old container before re-provisioning.
// Installs with managed volumes are refused (their data would be destroyed), and
// the caller must acknowledge that the old root filesystem is lost.
func (e *Engine) Update(installID string, req ReinstallRequest) (*Job, error) {
	release, err := e.reserve("update", installKey(installID))
	if err != nil {
		return nil, err
	}
	launched := false
	defer func() {
		if !launched {
			release()
		}
	}()

	inst, err := e.store.GetInstall(installID)
	if err != nil {
		return nil, fmt.Errorf("install %q not found", installID)
	}
	if inst.Status == "uninstalled" {
		return nil, fmt.Errorf("install %q is uninstalled — use reinstall instead", installID)
	}

	// Look up the app and verify there's actually a newer version
	app, ok := e.catalog.Get(inst.AppID)
	if !ok {
		return nil, fmt.Errorf("app %q not found in catalog", inst.AppID)
	}
	if !isNewerVersion(app.Version, inst.AppVersion) {
		return nil, fmt.Errorf("no update available: catalog version %s is not newer than installed %s", app.Version, inst.AppVersion)
	}
	if err := refuseManagedVolumes("update "+inst.AppName, inst.MountPoints); err != nil {
		return nil, err
	}
	if err := requireDataLossAck("Updating "+inst.AppName, req.AcknowledgeDataLoss); err != nil {
		return nil, err
	}

	job := e.newUpdateJob(inst, app, req)
	if err := validateInputs(app, job.Inputs); err != nil {
		return nil, err
	}
	if err := e.store.CreateJob(job); err != nil {
		return nil, fmt.Errorf("creating update job: %w", err)
	}
	e.rebind("update", job.ID, installKey(installID))

	snap := job.snapshot() // taken before the goroutine starts mutating job
	launched = true
	e.launch(job, release, func(ctx context.Context) {
		e.runRebuild(ctx, job, inst, app, fmt.Sprintf("update of %s from v%s to v%s", app.Name, inst.AppVersion, app.Version))
	})
	return snap, nil
}

// newUpdateJob builds the update job for an active install. Everything that
// defines the container's identity (hostname, network, MAC, devices, env vars,
// inputs) is carried forward so the replacement container is a drop-in for the
// old one; req only overrides sizing, storage, bridge and individual inputs.
func (e *Engine) newUpdateJob(inst *Install, app *catalog.AppManifest, req ReinstallRequest) *Job {
	// Use existing values with optional overrides
	storage := inst.Storage
	if req.Storage != "" {
		storage = req.Storage
	}
	bridge := inst.Bridge
	if req.Bridge != "" {
		bridge = req.Bridge
	}
	cores := inst.Cores
	if req.Cores > 0 {
		cores = req.Cores
	}
	memoryMB := inst.MemoryMB
	if req.MemoryMB > 0 {
		memoryMB = req.MemoryMB
	}
	diskGB := inst.DiskGB
	if req.DiskGB > 0 {
		diskGB = req.DiskGB
	}

	// Inputs: the install's saved values, then request overrides, then catalog
	// defaults for any inputs added since the original install.
	inputs := make(map[string]string, len(inst.Inputs)+len(req.Inputs))
	for k, v := range inst.Inputs {
		inputs[k] = v
	}
	for k, v := range req.Inputs {
		inputs[k] = v
	}
	for _, input := range app.Inputs {
		if _, exists := inputs[input.Key]; !exists && input.Default != nil {
			inputs[input.Key] = fmt.Sprintf("%v", input.Default)
		}
	}

	now := time.Now()
	return &Job{
		ID:           generateID(),
		Type:         JobTypeUpdate,
		State:        StateQueued,
		InstallID:    inst.ID,
		AppID:        inst.AppID,
		AppName:      inst.AppName,
		AppSource:    app.Source,
		Node:         e.cfg.NodeName,
		Pool:         inst.Pool,
		Storage:      storage,
		Bridge:       bridge,
		Cores:        cores,
		MemoryMB:     memoryMB,
		DiskGB:       diskGB,
		Hostname:     inst.Hostname,
		IPAddress:    inst.IPAddress,
		MACAddress:   inst.MACAddress,
		OnBoot:       inst.OnBoot,
		Unprivileged: inst.Unprivileged,
		Inputs:       inputs,
		Outputs:      make(map[string]string),
		MountPoints:  inst.MountPoints, // Carry mount points forward
		Devices:      inst.Devices,
		EnvVars:      inst.EnvVars,
		CPUPin:       inst.CPUPin, // Carry CPU pinning forward
		CreatedAt:    now,
		UpdatedAt:    now,
	}
}

// runRebuild replaces inst's container with a fresh one built from job. The old
// container is only touched after every side-effect-free check has passed and
// the job has not been cancelled; once it is gone the install is recorded as
// having no container, so a failure or restart can never leave a "running"
// install pointing at a container that no longer exists.
func (e *Engine) runRebuild(bg context.Context, job *Job, inst *Install, app *catalog.AppManifest, what string) {
	ictx := &installContext{ctx: bg, engine: e, job: job, manifest: app}
	ictx.info("Starting %s", what)

	// Prefer user-set MAC from install record; otherwise keep the old container's
	// MAC so DHCP hands the replacement the same IP.
	if inst.MACAddress != "" {
		ictx.hwAddr = inst.MACAddress
		ictx.info("Using stored MAC address: %s", ictx.hwAddr)
	} else if inst.CTID > 0 {
		if cfg, err := e.cm.GetConfig(bg, inst.CTID); err == nil {
			if net0, ok := cfg["net0"].(string); ok {
				ictx.hwAddr = extractHWAddr(net0)
				if ictx.hwAddr != "" {
					ictx.info("Preserved MAC address from container: %s", ictx.hwAddr)
				}
			}
		} else {
			ictx.warn("Could not read container config for MAC address: %v", err)
		}
	}

	// 1. Checks with no side effects. A failure here leaves everything as it was.
	if !e.runPipeline(ictx, preflightSteps) {
		ictx.info("The existing container CT %d was not touched", inst.CTID)
		return
	}
	if bg.Err() != nil {
		ictx.finish(StateCancelled, "cancelled by user")
		ictx.info("Cancelled before the existing container CT %d was touched", inst.CTID)
		return
	}

	// 2. Retire the old container. retireContainer re-checks the live config and
	// refuses if any managed volume would be deleted with it.
	if inst.CTID > 0 {
		ictx.transition("destroying_old_container")
		if err := e.retireContainer(bg, inst.CTID, ictx); err != nil {
			if errors.Is(err, errCancelledBeforeDestroy) {
				ictx.finish(StateCancelled, "cancelled by user")
				ictx.info("Cancelled before the existing container CT %d was touched", inst.CTID)
				return
			}
			ictx.log("error", "%v", err)
			ictx.finish(StateFailed, err.Error())
			return
		}
		inst.CTID = 0
		inst.Status = "error"
		if err := e.store.UpdateInstall(inst); err != nil {
			ictx.warn("Could not record that the old container is gone: %v", err)
		}
	}

	// 3. Build the replacement.
	if !e.runPipeline(ictx, createSteps) {
		ictx.warn("The old container was destroyed and the replacement failed; the install is marked as error")
		return
	}

	// 4. Record the result.
	e.commitRebuild(ictx, inst, app)
	ictx.info("Done: %s (CT %d).", what, job.CTID)
}

// commitRebuild records a successful rebuild: the job's terminal state and the
// install record it produced, in one transaction. If saving fails the new
// container is left running for a human; it is never destroyed here.
func (e *Engine) commitRebuild(ictx *installContext, inst *Install, app *catalog.AppManifest) {
	job := ictx.job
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

	now := time.Now()
	job.State = StateCompleted
	job.UpdatedAt = now
	job.CompletedAt = &now
	if err := e.store.CommitJobAndInstall(job, &updated); err != nil {
		ictx.log("error", "CT %d is provisioned and running, but saving the result failed: %v. "+
			"The container is left in place; the install record still describes the old state.", job.CTID, err)
		ictx.finish(StateFailed, fmt.Sprintf("saving result: %v (CT %d left running)", err, job.CTID))
		return
	}
	*inst = updated
	ictx.info("State: %s", StateCompleted)
}

// EditInstall recreates a container for an active install with modified settings.
// It preserves the MAC address so DHCP leases (and thus IP addresses) are
// maintained. It rebuilds from the current catalog recipe. Installs with managed
// volumes are refused, and the caller must acknowledge the root filesystem loss.
func (e *Engine) EditInstall(installID string, req EditRequest) (*Job, error) {
	release, err := e.reserve("edit", installKey(installID))
	if err != nil {
		return nil, err
	}
	launched := false
	defer func() {
		if !launched {
			release()
		}
	}()

	inst, err := e.store.GetInstall(installID)
	if err != nil {
		return nil, fmt.Errorf("install %q not found", installID)
	}
	if inst.Status == "uninstalled" {
		return nil, fmt.Errorf("install %q is uninstalled — cannot edit", installID)
	}

	// Validate edit request inputs
	if err := ValidateBridge(req.Bridge); err != nil {
		return nil, err
	}

	// Look up the app
	app, ok := e.catalog.Get(inst.AppID)
	if !ok {
		return nil, fmt.Errorf("app %q not found in catalog", inst.AppID)
	}
	if err := refuseManagedVolumes("edit "+inst.AppName, inst.MountPoints); err != nil {
		return nil, err
	}
	if err := requireDataLossAck("Editing "+inst.AppName, req.AcknowledgeDataLoss); err != nil {
		return nil, err
	}

	// Apply overrides with existing values as defaults
	cores := inst.Cores
	if req.Cores > 0 {
		cores = req.Cores
	}
	memoryMB := inst.MemoryMB
	if req.MemoryMB > 0 {
		memoryMB = req.MemoryMB
	}
	diskGB := inst.DiskGB
	if req.DiskGB > 0 {
		if req.DiskGB < inst.DiskGB {
			return nil, fmt.Errorf("cannot shrink disk from %d GB to %d GB (Proxmox limitation)", inst.DiskGB, req.DiskGB)
		}
		diskGB = req.DiskGB
	}
	bridge := inst.Bridge
	if req.Bridge != "" {
		bridge = req.Bridge
	}

	// Merge inputs: existing values + overlay from request
	inputs := make(map[string]string)
	for k, v := range inst.Inputs {
		inputs[k] = v
	}
	for k, v := range req.Inputs {
		inputs[k] = v
	}
	// Apply input defaults from manifest for any keys not yet set
	for _, input := range app.Inputs {
		if _, exists := inputs[input.Key]; !exists && input.Default != nil {
			inputs[input.Key] = fmt.Sprintf("%v", input.Default)
		}
	}

	now := time.Now()
	job := &Job{
		ID:           generateID(),
		Type:         JobTypeEdit,
		State:        StateQueued,
		AppID:        inst.AppID,
		AppName:      inst.AppName,
		AppSource:    app.Source,
		InstallID:    inst.ID,
		Node:         e.cfg.NodeName,
		Pool:         inst.Pool,
		Storage:      inst.Storage, // storage cannot change (volumes tied to it)
		Bridge:       bridge,
		Cores:        cores,
		MemoryMB:     memoryMB,
		DiskGB:       diskGB,
		Hostname:     inst.Hostname,
		IPAddress:    inst.IPAddress,
		MACAddress:   inst.MACAddress,
		OnBoot:       inst.OnBoot,
		Unprivileged: inst.Unprivileged,
		Inputs:       inputs,
		Outputs:      make(map[string]string),
		MountPoints:  inst.MountPoints, // carry mount points forward
		Devices:      inst.Devices,
		EnvVars:      inst.EnvVars,
		CPUPin:       inst.CPUPin, // carry CPU pinning forward
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	// If the request includes explicit device list, use it instead of the existing one
	if req.Devices != nil {
		job.Devices = *req.Devices
	}
	// If the request includes explicit CPU pin, use it instead of the existing one
	if req.CPUPin != nil {
		job.CPUPin = *req.CPUPin
	}
	// onboot travels with the rebuild: the replacement is created with it and
	// the install record takes it only when the rebuild commits.
	if req.OnBoot != nil {
		job.OnBoot = *req.OnBoot
	}
	if err := validateInputs(app, job.Inputs); err != nil {
		return nil, err
	}

	if err := e.store.CreateJob(job); err != nil {
		return nil, fmt.Errorf("creating edit job: %w", err)
	}
	e.rebind("edit", job.ID, installKey(installID))

	snap := job.snapshot() // taken before the goroutine starts mutating job
	launched = true
	e.launch(job, release, func(ctx context.Context) {
		e.runRebuild(ctx, job, inst, app, fmt.Sprintf("edit of %s (CTID %d)", app.Name, inst.CTID))
	})
	return snap, nil
}


// validMAC matches a standard colon-separated MAC address (e.g. BC:24:11:AB:CD:EF).
// Kept as an alias to validMACRe in security.go for use by extractHWAddr.
var validMAC = validMACRe

// extractHWAddr parses a Proxmox net0 config string and returns the hwaddr value.
// Example input: "name=eth0,bridge=vmbr0,hwaddr=BC:24:11:AB:CD:EF,ip=dhcp"
// Returns empty string if the value is missing or doesn't match MAC format.
func extractHWAddr(net0 string) string {
	for _, part := range strings.Split(net0, ",") {
		if strings.HasPrefix(part, "hwaddr=") {
			mac := strings.TrimPrefix(part, "hwaddr=")
			if validMAC.MatchString(mac) {
				return mac
			}
			return ""
		}
	}
	return ""
}

// ReconfigureInstall applies in-place changes to an active install without
// destroying/recreating the container. Resource changes (cores, memory) are
// applied via the Proxmox API. Input changes trigger the app's configure()
// lifecycle method inside the container. This is a synchronous operation.
func (e *Engine) ReconfigureInstall(installID string, req ReconfigureRequest) (*Install, error) {
	release, err := e.reserve("reconfigure", installKey(installID))
	if err != nil {
		return nil, err
	}
	defer release()
	inst, err := e.store.GetInstall(installID)
	if err != nil {
		return nil, fmt.Errorf("install %q not found", installID)
	}
	if inst.Status == "uninstalled" || inst.CTID == 0 {
		return nil, fmt.Errorf("install %q has no active container", installID)
	}

	ctx := context.Background()

	// Apply resource changes via Proxmox API (works on running or stopped containers)
	resourceChanged := false
	if req.Cores > 0 && req.Cores != inst.Cores {
		resourceChanged = true
		inst.Cores = req.Cores
	}
	if req.MemoryMB > 0 && req.MemoryMB != inst.MemoryMB {
		resourceChanged = true
		inst.MemoryMB = req.MemoryMB
	}

	// Apply onboot (auto-start) change via Proxmox API — works on running or stopped containers
	if req.OnBoot != nil && *req.OnBoot != inst.OnBoot {
		resourceChanged = true
		inst.OnBoot = *req.OnBoot
	}

	if resourceChanged {
		params := url.Values{}
		if req.Cores > 0 {
			params.Set("cores", strconv.Itoa(inst.Cores))
		}
		if req.MemoryMB > 0 {
			params.Set("memory", strconv.Itoa(inst.MemoryMB))
		}
		if req.OnBoot != nil {
			if inst.OnBoot {
				params.Set("onboot", "1")
			} else {
				params.Set("onboot", "0")
			}
		}
		if err := e.cm.UpdateConfig(ctx, inst.CTID, params); err != nil {
			return nil, fmt.Errorf("updating container config: %w", err)
		}
	}

	// Apply input changes and run configure() if needed
	inputsChanged := false
	if len(req.Inputs) > 0 {
		if inst.Inputs == nil {
			inst.Inputs = make(map[string]string)
		}
		for k, v := range req.Inputs {
			if inst.Inputs[k] != v {
				inst.Inputs[k] = v
				inputsChanged = true
			}
		}
	}

	if inputsChanged {
		// Push updated inputs.json into the container
		if err := pushInputsJSON(inst.CTID, e.cm, inst.Inputs); err != nil {
			return nil, fmt.Errorf("pushing updated inputs: %w", err)
		}

		// Look up the app to get the provision script path
		app, ok := e.catalog.Get(inst.AppID)
		if ok && app.Provisioning.Script != "" {
			envVars := mergeEnvVars(app.Provisioning.Env, inst.EnvVars)
			cmd := buildProvisionCommand(app.Provisioning.Script, "configure", envVars)
			result, err := e.cm.ExecStream(inst.CTID, cmd, func(line string) {
				// Not tracked as job logs (synchronous op), but outputs emitted by
				// configure() (e.g. a changed password) must update the install.
				collectConfigureOutput(inst, line)
			})
			if err != nil {
				return nil, fmt.Errorf("running configure: %w", err)
			}
			if result.ExitCode != 0 {
				return nil, fmt.Errorf("configure exited with code %d", result.ExitCode)
			}
		}
	}

	// Update the install record. The container was already changed above, so a
	// failed save is reported rather than presented as success.
	if err := e.store.UpdateInstall(inst); err != nil {
		return nil, fmt.Errorf("container %d was reconfigured but the install record could not be saved: %w", inst.CTID, err)
	}

	return inst, nil
}

// --- Stack operations ---

// GetStack returns a stack by ID.
func (e *Engine) GetStack(id string) (*Stack, error) {
	return e.store.GetStack(id)
}

// GetStackDetail returns a stack enriched with live data.
func (e *Engine) GetStackDetail(id string) (*StackDetail, error) {
	stack, err := e.store.GetStack(id)
	if err != nil {
		return nil, err
	}

	detail := &StackDetail{Stack: *stack}

	if stack.Status != "uninstalled" && stack.CTID > 0 {
		ctx := context.Background()
		if sd, err := e.cm.StatusDetail(ctx, stack.CTID); err == nil {
			detail.Live = sd
			detail.Status = sd.Status
		}
		if ip, err := e.cm.GetIP(stack.CTID); err == nil && ip != "" {
			detail.IP = ip
		}
	}

	return detail, nil
}

// ListStacks returns all stacks.
func (e *Engine) ListStacks() ([]*Stack, error) {
	return e.store.ListStacks()
}

// ListStacksEnriched returns all stacks with live data from Proxmox.
// Live data is fetched concurrently across all active stacks.
func (e *Engine) ListStacksEnriched() ([]*StackListItem, error) {
	stacks, err := e.store.ListStacks()
	if err != nil {
		return nil, err
	}

	ctx := context.Background()
	items := make([]*StackListItem, len(stacks))
	var wg sync.WaitGroup

	for i, stack := range stacks {
		items[i] = &StackListItem{Stack: *stack}

		if stack.Status == "uninstalled" || stack.CTID == 0 {
			continue
		}

		wg.Add(1)
		go func(item *StackListItem, ctid int) {
			defer wg.Done()
			if sd, err := e.cm.StatusDetail(ctx, ctid); err == nil {
				item.Status = sd.Status
				item.Uptime = sd.Uptime
				item.Live = sd
			}
			if ip, err := e.cm.GetIP(ctid); err == nil && ip != "" {
				item.IP = ip
			}
		}(items[i], stack.CTID)
	}

	wg.Wait()
	return items, nil
}

// StartStackContainer starts a stopped stack container.
func (e *Engine) StartStackContainer(stackID string) error {
	release, err := e.reserve("start", stackKey(stackID))
	if err != nil {
		return err
	}
	defer release()
	stack, err := e.store.GetStack(stackID)
	if err != nil {
		return fmt.Errorf("stack %q not found", stackID)
	}
	if stack.Status == "uninstalled" || stack.CTID == 0 {
		return fmt.Errorf("stack %q has no active container", stackID)
	}
	return e.cm.Start(context.Background(), stack.CTID)
}

// StopStackContainer gracefully stops a stack container.
func (e *Engine) StopStackContainer(stackID string) error {
	release, err := e.reserve("stop", stackKey(stackID))
	if err != nil {
		return err
	}
	defer release()
	stack, err := e.store.GetStack(stackID)
	if err != nil {
		return fmt.Errorf("stack %q not found", stackID)
	}
	if stack.Status == "uninstalled" || stack.CTID == 0 {
		return fmt.Errorf("stack %q has no active container", stackID)
	}
	return e.cm.Shutdown(context.Background(), stack.CTID, 30)
}

// RestartStackContainer stops then starts a stack container.
func (e *Engine) RestartStackContainer(ctx context.Context, stackID string) error {
	release, err := e.reserve("restart", stackKey(stackID))
	if err != nil {
		return err
	}
	defer release()
	stack, err := e.store.GetStack(stackID)
	if err != nil {
		return fmt.Errorf("stack %q not found", stackID)
	}
	if stack.Status == "uninstalled" || stack.CTID == 0 {
		return fmt.Errorf("stack %q has no active container", stackID)
	}
	if err := e.cm.Shutdown(ctx, stack.CTID, 30); err != nil {
		_ = e.cm.Stop(ctx, stack.CTID)
	}
	time.Sleep(2 * time.Second)
	return e.cm.Start(ctx, stack.CTID)
}

// UninstallStack destroys a stack's container.
func (e *Engine) UninstallStack(stackID string) (*Job, error) {
	release, err := e.reserve("uninstall", stackKey(stackID))
	if err != nil {
		return nil, err
	}
	launched := false
	defer func() {
		if !launched {
			release()
		}
	}()

	stack, err := e.store.GetStack(stackID)
	if err != nil {
		return nil, fmt.Errorf("stack %q not found", stackID)
	}

	now := time.Now()
	job := &Job{
		ID:        generateID(),
		Type:      JobTypeUninstall,
		State:     StateQueued,
		AppID:     "stack:" + stack.Name,
		AppName:   stack.Name,
		CTID:      stack.CTID,
		Node:      stack.Node,
		Pool:      stack.Pool,
		StackID:   stack.ID,
		CreatedAt: now,
		UpdatedAt: now,
	}

	if err := e.store.CreateJob(job); err != nil {
		return nil, fmt.Errorf("creating uninstall job: %w", err)
	}
	e.rebind("uninstall", job.ID, stackKey(stackID))

	snap := job.snapshot() // taken before the goroutine starts mutating job
	launched = true
	go func() {
		defer release()
		e.runStackUninstall(job, stack)
	}()

	return snap, nil
}

func (e *Engine) runStackUninstall(job *Job, stack *Stack) {
	ctx := &installContext{engine: e, job: job}

	ctx.info("Starting uninstall of stack %s (CTID %d)", stack.Name, stack.CTID)

	bgCtx := context.Background()
	ctGone := stack.CTID <= 0 // no valid container (e.g. failed edit)

	if ctGone {
		ctx.info("No valid container (CTID %d) — skipping Proxmox cleanup", stack.CTID)
	}

	// Stop container
	if !ctGone {
		ctx.transition("stopping")
		if err := e.cm.Shutdown(bgCtx, stack.CTID, 30); err != nil {
			if isContainerGone(err) {
				ctx.info("Container %d already removed — skipping stop/destroy", stack.CTID)
				ctGone = true
			} else {
				ctx.warn("Graceful shutdown failed: %v — forcing stop", err)
				if err := e.cm.Stop(bgCtx, stack.CTID); err != nil {
					if isContainerGone(err) {
						ctx.info("Container %d already removed — skipping destroy", stack.CTID)
						ctGone = true
					}
				}
			}
		}
	}

	// Destroy container with retries
	if !ctGone {
		ctx.transition("destroying")
		var destroyErr error
		for attempt := 0; attempt < 5; attempt++ {
			if attempt > 0 {
				time.Sleep(5 * time.Second)
			}
			destroyErr = e.cm.Destroy(bgCtx, stack.CTID)
			if destroyErr == nil {
				break
			}
			if isContainerGone(destroyErr) {
				ctx.info("Container %d already removed", stack.CTID)
				destroyErr = nil
				break
			}
			ctx.warn("Destroy attempt %d failed: %v", attempt+1, destroyErr)
		}
		if destroyErr != nil {
			ctx.log("error", "Failed to destroy container: %v", destroyErr)
			job.State = StateFailed
			job.Error = fmt.Sprintf("destroy: %v", destroyErr)
			now := time.Now()
			job.UpdatedAt = now
			job.CompletedAt = &now
			e.store.UpdateJob(job)
			return
		}
	}

	// Remove stack record
	e.store.DeleteStack(stack.ID)

	ctx.transition(StateCompleted)
	now := time.Now()
	job.CompletedAt = &now
	e.store.UpdateJob(job)
	ctx.info("Stack %s uninstalled. Container %d destroyed.", stack.Name, stack.CTID)
}

// EditStack recreates a stack's container with modified settings, preserving
// its MAC address. Stacks with managed volumes are refused, and the caller must
// acknowledge that the old root filesystem is lost.
func (e *Engine) EditStack(stackID string, req EditRequest) (*Job, error) {
	release, err := e.reserve("edit", stackKey(stackID))
	if err != nil {
		return nil, err
	}
	launched := false
	defer func() {
		if !launched {
			release()
		}
	}()

	stack, err := e.store.GetStack(stackID)
	if err != nil {
		return nil, fmt.Errorf("stack %q not found", stackID)
	}
	if stack.Status == "uninstalled" {
		return nil, fmt.Errorf("stack %q is uninstalled — cannot edit", stackID)
	}

	// Validate edit request inputs
	if err := ValidateBridge(req.Bridge); err != nil {
		return nil, err
	}
	if err := refuseManagedVolumes("edit stack "+stack.Name, stack.MountPoints); err != nil {
		return nil, err
	}
	if err := requireDataLossAck("Editing stack "+stack.Name, req.AcknowledgeDataLoss); err != nil {
		return nil, err
	}

	// Every member must still exist and validate before anything is touched.
	manifests := make([]*catalog.AppManifest, 0, len(stack.Apps))
	for _, sa := range stack.Apps {
		m, ok := e.catalog.Get(sa.AppID)
		if !ok {
			return nil, fmt.Errorf("app %q not found in catalog", sa.AppID)
		}
		if err := m.Validate(); err != nil {
			return nil, fmt.Errorf("app %q: %w", sa.AppID, err)
		}
		if err := validateInputs(m, sa.Inputs); err != nil {
			return nil, fmt.Errorf("app %q: %w", sa.AppID, err)
		}
		manifests = append(manifests, m)
	}

	// Apply overrides
	cores := stack.Cores
	if req.Cores > 0 {
		cores = req.Cores
	}
	memoryMB := stack.MemoryMB
	if req.MemoryMB > 0 {
		memoryMB = req.MemoryMB
	}
	diskGB := stack.DiskGB
	if req.DiskGB > 0 {
		if req.DiskGB < stack.DiskGB {
			return nil, fmt.Errorf("cannot shrink disk from %d GB to %d GB (Proxmox limitation)", stack.DiskGB, req.DiskGB)
		}
		diskGB = req.DiskGB
	}
	bridge := stack.Bridge
	if req.Bridge != "" {
		bridge = req.Bridge
	}

	now := time.Now()
	job := &Job{
		ID:           generateID(),
		Type:         JobTypeEdit,
		State:        StateQueued,
		AppID:        "stack:" + stack.Name,
		AppName:      stack.Name,
		Node:         e.cfg.NodeName,
		Pool:         stack.Pool,
		Storage:      stack.Storage, // storage cannot change (volumes tied to it)
		Bridge:       bridge,
		Cores:        cores,
		MemoryMB:     memoryMB,
		DiskGB:       diskGB,
		Hostname:     stack.Hostname,
		IPAddress:    stack.IPAddress,
		MACAddress:   stack.MACAddress,
		OnBoot:       stack.OnBoot,
		Unprivileged: stack.Unprivileged,
		Inputs:       make(map[string]string),
		Outputs:      make(map[string]string),
		MountPoints:  stack.MountPoints, // carry mount points forward
		Devices:      stack.Devices,
		EnvVars:      stack.EnvVars,
		StackID:      stack.ID,
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	if err := e.store.CreateJob(job); err != nil {
		return nil, fmt.Errorf("creating stack edit job: %w", err)
	}
	e.rebind("edit", job.ID, stackKey(stackID))

	snap := job.snapshot() // taken before the goroutine starts mutating job
	launched = true
	e.launch(job, release, func(ctx context.Context) {
		e.runStackEdit(ctx, job, stack, manifests)
	})
	return snap, nil
}

func (e *Engine) runStackEdit(bgCtx context.Context, job *Job, stack *Stack, manifests []*catalog.AppManifest) {
	ctx := &installContext{ctx: bgCtx, engine: e, job: job}
	ctx.info("Starting edit of stack %s (CTID %d)", stack.Name, stack.CTID)

	// Prefer user-set MAC from stack record; fall back to extracting from container
	if stack.MACAddress != "" {
		ctx.hwAddr = stack.MACAddress
		ctx.info("Using stored MAC address: %s", ctx.hwAddr)
	} else if stack.CTID > 0 {
		if cfg, err := e.cm.GetConfig(bgCtx, stack.CTID); err == nil {
			if net0, ok := cfg["net0"].(string); ok {
				ctx.hwAddr = extractHWAddr(net0)
				if ctx.hwAddr != "" {
					ctx.info("Preserved MAC address from container: %s", ctx.hwAddr)
				}
			}
		} else {
			ctx.warn("Could not read container config for MAC address: %v", err)
		}
	}

	// Checks with no side effects, before the old container is touched.
	ctx.transition(StateValidateRequest)
	preflight := func() error {
		if err := validateCommonInputs(job.Hostname, job.Bridge, job.IPAddress, job.MACAddress, job.EnvVars, job.Devices); err != nil {
			return err
		}
		for _, m := range manifests {
			if err := ValidateExtraConfig(m.LXC.ExtraConfig); err != nil {
				return fmt.Errorf("extra LXC config for %s: %w", m.ID, err)
			}
		}
		return stepValidatePlacement(ctx)
	}
	if err := preflight(); err != nil {
		if bgCtx.Err() != nil {
			ctx.finish(StateCancelled, "cancelled by user")
		} else {
			ctx.log("error", "Failed preflight: %v", err)
			ctx.finish(StateFailed, fmt.Sprintf("preflight: %v", err))
		}
		ctx.info("The existing container CT %d was not touched", stack.CTID)
		return
	}
	if bgCtx.Err() != nil {
		ctx.finish(StateCancelled, "cancelled by user")
		ctx.info("Cancelled before the existing container CT %d was touched", stack.CTID)
		return
	}

	if stack.CTID > 0 {
		ctx.transition("destroying_old_container")
		if err := e.retireContainer(bgCtx, stack.CTID, ctx); err != nil {
			if errors.Is(err, errCancelledBeforeDestroy) {
				ctx.finish(StateCancelled, "cancelled by user")
				ctx.info("Cancelled before the existing container CT %d was touched", stack.CTID)
				return
			}
			ctx.log("error", "%v", err)
			ctx.finish(StateFailed, err.Error())
			return
		}
		stack.CTID = 0
		stack.Status = "error"
		if err := e.store.UpdateStack(stack); err != nil {
			ctx.warn("Could not record that the old container is gone: %v", err)
		}
	}

	// Re-run the full stack install pipeline (reuses hwAddr via the installContext)
	e.runStackInstallWithHWAddr(bgCtx, job, stack, manifests, ctx.hwAddr)
	if job.State == StateFailed {
		ctx.warn("The old container was destroyed and the replacement failed; the stack is marked as error")
	}
}

// runStackInstallWithHWAddr re-runs the stack install pipeline preserving the MAC address.
// On success, updates the existing stack record instead of creating a new one.
func (e *Engine) runStackInstallWithHWAddr(bgCtx context.Context, job *Job, stack *Stack, manifests []*catalog.AppManifest, hwAddr string) {
	ctx := &installContext{
		ctx:    bgCtx,
		engine: e,
		job:    job,
		hwAddr: hwAddr,
	}

	ctx.info("Recreating stack %s with %d apps", stack.Name, len(stack.Apps))

	// Build fresh StackApp entries from existing stack (preserve inputs)
	apps := make([]StackApp, len(stack.Apps))
	copy(apps, stack.Apps)
	for i := range apps {
		apps[i].Status = "pending"
		apps[i].Error = ""
		apps[i].Outputs = make(map[string]string)
	}

	// Step 1: Validate manifests
	ctx.transition(StateValidateManifest)
	for _, m := range manifests {
		if err := m.Validate(); err != nil {
			ctx.failJob("validate_manifest: %v", err)
			return
		}
	}

	// Step 2: Allocate CTID (under lock to prevent races with concurrent installs)
	ctx.transition(StateAllocateCTID)
	e.ctidMu.Lock()
	ctid, err := e.cm.AllocateCTID(bgCtx)
	if err != nil {
		e.ctidMu.Unlock()
		ctx.failJob("allocate_ctid: %v", err)
		return
	}
	ctx.job.CTID = ctid
	ctx.job.UpdatedAt = time.Now()
	e.store.UpdateJob(ctx.job)
	ctx.info("Allocated CTID: %d", ctid)

	// Step 3: Create container with preserved MAC (ctidMu released after Create)
	ctx.transition(StateCreateContainer)
	template := e.cm.ResolveTemplate(bgCtx, stack.OSTemplate, job.Storage)

	featureSet := make(map[string]bool)
	for _, m := range manifests {
		for _, f := range m.LXC.Defaults.Features {
			featureSet[f] = true
		}
	}
	var features []string
	for f := range featureSet {
		features = append(features, f)
	}

	opts := CreateOptions{
		CTID:         ctid,
		OSTemplate:   template,
		Storage:      job.Storage,
		RootFSSize:   job.DiskGB,
		Cores:        job.Cores,
		MemoryMB:     job.MemoryMB,
		Bridge:       job.Bridge,
		HWAddr:       hwAddr,
		Hostname:     job.Hostname,
		IPAddress:    job.IPAddress,
		Unprivileged: job.Unprivileged,
		Pool:         job.Pool,
		Features:     features,
		OnBoot:       job.OnBoot,
		Tags:         buildTags("appstore;stack;managed", job.ExtraTags),
	}

	// Bind mounts are applied after creation, as in a fresh stack install.
	createMounts, bindMounts := stackMountOptions(job)
	opts.MountPoints = createMounts

	ctx.info("Creating container %d (template=%s, %d cores, %d MB, %d GB)", ctid, template, opts.Cores, opts.MemoryMB, opts.RootFSSize)
	if hwAddr != "" {
		ctx.info("Using preserved MAC address: %s", hwAddr)
	}
	if err := e.cm.Create(context.WithoutCancel(bgCtx), opts); err != nil {
		e.ctidMu.Unlock()
		ctx.warn("Creating CT %d failed; Proxmox may have left a partial container. It will not be destroyed automatically.", ctid)
		ctx.failJob("create_container: %v", err)
		return
	}
	e.ctidMu.Unlock()
	if err := ctx.recordCreated(ctid); err != nil {
		ctx.failJob("create_container: %v", err)
		return
	}
	if err := e.applyBindMounts(ctid, job.Unprivileged, bindMounts, ctx.info, ctx.warn); err != nil {
		ctx.failJob("%v", err)
		return
	}

	// Aggregate GPU devices from all app manifests in the stack
	var allStackDevices []DevicePassthrough
	for _, m := range manifests {
		if len(m.GPU.Profiles) > 0 && e.cfg.GPU.Policy != config.GPUPolicyNone {
			// Take the first profile for each app that matches
			for _, profile := range m.GPU.Profiles {
				if devs, ok := gpuProfiles[profile]; ok {
					available, missing := validateGPUDevices(devs)
					if len(missing) > 0 && m.GPU.Required {
						ctx.failJob("GPU required for app %q but device(s) not found on host: %s", m.ID, strings.Join(missing, ", "))
						return
					}
					allStackDevices = append(allStackDevices, available...)
					break
				}
			}
		}
	}
	// Keep the stack's saved devices and add the manifests' GPU devices.
	job.Devices = mergeDevices(job.Devices, allStackDevices)

	// Filter devices against allowed list when policy is allowlist
	if len(job.Devices) > 0 && e.cfg.GPU.Policy == config.GPUPolicyAllowlist {
		job.Devices = filterAllowedDevices(job.Devices, e.cfg.GPU.AllowedDevices)
	}

	// Configure devices
	if len(job.Devices) > 0 {
		ctx.info("Configuring %d device passthrough(s)...", len(job.Devices))
		if err := e.cm.ConfigureDevices(ctid, job.Devices); err != nil {
			ctx.failJob("configure_devices: %v", err)
			return
		}
		if hasNvidiaDevices(job.Devices) {
			libPath, _ := resolveNvidiaLibPath()
			if libPath != "" {
				nextMP := len(job.MountPoints)
				e.cm.MountHostPath(ctid, nextMP, libPath, nvidiaContainerLibPath, true)
			}
		}
	}

	// Apply extra LXC config from all manifests (with validation)
	for _, m := range manifests {
		if len(m.LXC.ExtraConfig) > 0 {
			if err := ValidateExtraConfig(m.LXC.ExtraConfig); err != nil {
				ctx.failJob("extra LXC config validation for %s: %v", m.ID, err)
				return
			}
			e.cm.AppendLXCConfig(ctid, m.LXC.ExtraConfig)
		}
	}

	if bgCtx.Err() != nil {
		ctx.warn("Job cancelled by user")
		e.cleanupCancelledJob(ctx)
		return
	}

	// Start container
	ctx.transition(StateStartContainer)
	if err := e.cm.Start(bgCtx, ctid); err != nil {
		if bgCtx.Err() != nil {
			ctx.warn("Job cancelled by user")
			e.cleanupCancelledJob(ctx)
			return
		}
		ctx.failJob("start_container: %v", err)
		return
	}

	// Wait for network (IP + DNS)
	ctx.transition(StateWaitForNetwork)
	gotIP := false
	for i := 0; i < 15; i++ {
		ip, err := e.cm.GetIP(ctid)
		if err == nil && ip != "" && ip != "127.0.0.1" {
			ctx.info("Container %d has IP: %s", ctid, ip)
			gotIP = true
			break
		}
		time.Sleep(2 * time.Second)
	}
	if gotIP {
		for i := 0; i < 10; i++ {
			result, err := e.cm.Exec(ctid, []string{
				"sh", "-c", "getent hosts deb.debian.org >/dev/null 2>&1 || host deb.debian.org >/dev/null 2>&1 || nslookup deb.debian.org >/dev/null 2>&1",
			})
			if err == nil && result.ExitCode == 0 {
				ctx.info("DNS resolution verified")
				break
			}
			if i == 0 {
				ctx.info("Waiting for DNS resolution...")
			}
			time.Sleep(3 * time.Second)
		}
	}

	// GPU runtime setup
	if hasNvidiaDevices(job.Devices) {
		ldconfContent := nvidiaContainerLibPath + "\n"
		for _, cmd := range [][]string{
			{"mkdir", "-p", "/etc/ld.so.conf.d"},
			{"sh", "-c", fmt.Sprintf("echo '%s' > %s", ldconfContent, nvidiaLdconfPath)},
			{"ldconfig"},
		} {
			e.cm.Exec(ctid, cmd)
		}
	}

	// Install base packages
	ctx.transition(StateInstallBasePkgs)
	if err := stepInstallBasePackages(ctx); err != nil {
		ctx.failJob("install_base_packages: %v", err)
		return
	}

	// Push SDK
	ctx.transition(StatePushAssets)
	if err := ensurePython(ctid, e.cm); err != nil {
		ctx.failJob("push_assets: %v", err)
		return
	}
	if err := pushSDK(ctid, e.cm); err != nil {
		ctx.failJob("push_assets: %v", err)
		return
	}
	mergedPerms := mergeAllPermissions(manifests)
	if err := pushPermissionsJSON(ctid, e.cm, mergedPerms); err != nil {
		ctx.failJob("push_assets: %v", err)
		return
	}

	// Provision each app
	ctx.transition(StateProvision)
	allOutputs := make(map[string]string)

	for i, app := range apps {
		if bgCtx.Err() != nil {
			ctx.warn("Job cancelled by user before provisioning %s", app.AppName)
			e.cleanupCancelledJob(ctx)
			return
		}
		manifest := manifests[i]
		apps[i].Status = "provisioning"
		ctx.info("[%d/%d] Provisioning: %s", i+1, len(apps), app.AppName)

		appProvisionDir := filepath.Join(manifest.DirPath, "provision")
		if _, err := os.Stat(appProvisionDir); os.IsNotExist(err) {
			apps[i].Status = "failed"
			apps[i].Error = "provision directory not found"
			continue
		}

		targetProvisionDir := "/opt/appstore/provision/" + app.AppID
		e.cm.Exec(ctid, []string{"mkdir", "-p", targetProvisionDir})
		entries, _ := os.ReadDir(appProvisionDir)
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			src := filepath.Join(appProvisionDir, entry.Name())
			e.cm.Push(ctid, src, targetProvisionDir+"/"+entry.Name(), "0755")
		}

		templatesDir := filepath.Join(manifest.DirPath, "templates")
		if _, err := os.Stat(templatesDir); err == nil {
			e.cm.Exec(ctid, []string{"mkdir", "-p", "/opt/appstore/templates"})
			tEntries, _ := os.ReadDir(templatesDir)
			for _, te := range tEntries {
				if !te.IsDir() {
					e.cm.Push(ctid, filepath.Join(templatesDir, te.Name()), "/opt/appstore/templates/"+te.Name(), "0644")
				}
			}
		}

		e.cm.Exec(ctid, []string{"mkdir", "-p", "/opt/appstore/" + app.AppID})
		pushInputsJSONToPath(ctid, e.cm, app.Inputs, "/opt/appstore/"+app.AppID+"/inputs.json")

		envVars := mergeEnvVars(manifest.Provisioning.Env, job.EnvVars)
		cmd := buildStackProvisionCommand(app.AppID, manifest.Provisioning.Script, "install", envVars)

		appOutputs := make(map[string]string)
		result, err := e.cm.ExecStream(ctid, cmd, func(line string) {
			line = strings.TrimSpace(line)
			if line == "" {
				return
			}
			if strings.HasPrefix(line, "@@APPLOG@@") {
				jsonStr := strings.TrimPrefix(line, "@@APPLOG@@")
				entry, ok := parseAppLog(jsonStr)
				if !ok {
					ctx.info("[%s] %s", app.AppID, line)
					return
				}
				if entry.Level == "output" {
					if entry.Key != "" {
						appOutputs[entry.Key] = entry.Value
					}
				} else if entry.Msg != "" {
					ctx.log(entry.Level, "[%s] %s", app.AppID, entry.Msg)
				}
			} else {
				ctx.info("[%s] %s", app.AppID, line)
			}
		})

		if err != nil || (result != nil && result.ExitCode != 0) {
			apps[i].Status = "failed"
			if err != nil {
				apps[i].Error = err.Error()
			} else {
				apps[i].Error = fmt.Sprintf("exit code %d", result.ExitCode)
			}
			continue
		}

		apps[i].Status = "completed"
		apps[i].AppVersion = manifest.Version
		apps[i].Outputs = appOutputs
		for k, v := range appOutputs {
			allOutputs[app.AppID+"."+k] = v
		}
	}

	// Collect manifest outputs
	ip, _ := e.cm.GetIP(ctid)
	for i, app := range apps {
		manifest := manifests[i]
		for _, out := range manifest.Outputs {
			value := renderOutputTemplate(out.Value, ip, ctid, app.Inputs)
			allOutputs[app.AppID+"."+out.Key] = value
			if apps[i].Outputs == nil {
				apps[i].Outputs = make(map[string]string)
			}
			apps[i].Outputs[out.Key] = value
		}
	}

	job.Outputs = allOutputs

	if bgCtx.Err() != nil {
		ctx.warn("Job cancelled by user")
		e.cleanupCancelledJob(ctx)
		return
	}
	// A rebuild is only a success if every member was provisioned; otherwise
	// the replacement is removed and the stack stays marked as error.
	var failed []string
	for _, a := range apps {
		if a.Status != "completed" {
			failed = append(failed, fmt.Sprintf("%s (%s)", a.AppID, a.Error))
		}
	}
	if len(failed) > 0 {
		ctx.failJob("provisioning failed for: %s", strings.Join(failed, ", "))
		return
	}

	// Record the job result and the updated stack in one transaction.
	updated := *stack
	updated.CTID = ctid
	updated.Status = "running"
	updated.Bridge = job.Bridge
	updated.Cores = job.Cores
	updated.MemoryMB = job.MemoryMB
	updated.DiskGB = job.DiskGB
	updated.Apps = apps
	updated.MountPoints = job.MountPoints
	updated.Devices = job.Devices
	now := time.Now()
	job.State = StateCompleted
	job.UpdatedAt = now
	job.CompletedAt = &now
	if err := e.store.CommitJobAndStack(job, &updated); err != nil {
		ctx.log("error", "CT %d is provisioned and running, but saving the result failed: %v. "+
			"The container is left in place; the stack record still describes the old state.", ctid, err)
		ctx.finish(StateFailed, fmt.Sprintf("saving result: %v (CT %d left running)", err, ctid))
		return
	}
	*stack = updated
	ctx.info("State: %s", StateCompleted)

	ctx.info("Stack edit complete! %s CT %d recreated with preserved MAC address.", stack.Name, ctid)
}

// GetStorageInfo returns resolved storage information for a Proxmox storage ID.
func (e *Engine) GetStorageInfo(ctx context.Context, storageID string) (*StorageInfo, error) {
	return e.cm.GetStorageInfo(ctx, storageID)
}

// ListStorages returns all available storages suitable for containers.
func (e *Engine) ListStorages(ctx context.Context) ([]StorageInfo, error) {
	return e.cm.ListStorages(ctx)
}

// ListBridges returns all available network bridges.
func (e *Engine) ListBridges(ctx context.Context) ([]BridgeInfo, error) {
	return e.cm.ListBridges(ctx)
}

// ListOSTemplates returns available OS templates from the Proxmox appliance list.
func (e *Engine) ListOSTemplates(ctx context.Context) ([]OSTemplate, error) {
	return e.cm.ListOSTemplates(ctx)
}

// ListPCIDevices returns all PCI devices from the Proxmox hardware API.
func (e *Engine) ListPCIDevices(ctx context.Context) ([]PCIDevice, error) {
	return e.cm.ListPCIDevices(ctx)
}

// isNewerVersion returns true if catalog version is strictly greater than installed version.
// Parses "major.minor.patch" semver (strips leading "v"). Falls back to string inequality on parse failure.
func isNewerVersion(catalog, installed string) bool {
	parse := func(s string) (int, int, int, bool) {
		s = strings.TrimPrefix(s, "v")
		parts := strings.SplitN(s, ".", 3)
		if len(parts) != 3 {
			return 0, 0, 0, false
		}
		major, e1 := strconv.Atoi(parts[0])
		minor, e2 := strconv.Atoi(parts[1])
		// Strip pre-release suffix (e.g. "1-beta")
		patchStr := strings.SplitN(parts[2], "-", 2)[0]
		patch, e3 := strconv.Atoi(patchStr)
		if e1 != nil || e2 != nil || e3 != nil {
			return 0, 0, 0, false
		}
		return major, minor, patch, true
	}

	cMaj, cMin, cPatch, cOK := parse(catalog)
	iMaj, iMin, iPatch, iOK := parse(installed)
	if !cOK || !iOK {
		return catalog != installed
	}

	if cMaj != iMaj {
		return cMaj > iMaj
	}
	if cMin != iMin {
		return cMin > iMin
	}
	return cPatch > iPatch
}

func generateID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// isContainerGone returns true if the error indicates the container or its
// config no longer exists on the Proxmox node (already destroyed externally).
func isContainerGone(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "does not exist") ||
		strings.Contains(msg, "no such container") ||
		strings.Contains(msg, "not found")
}