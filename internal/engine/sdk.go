package engine

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/battlewithbytes/pve-appstore/internal/catalog"
	appstoresdk "github.com/battlewithbytes/pve-appstore/sdk"
)

const (
	// sdkTargetDir is where the Python SDK is installed inside containers.
	sdkTargetDir = "/opt/appstore/sdk"
	// provisionDir is where app scripts and assets live inside containers.
	provisionTargetDir = "/opt/appstore/provision"
	// inputsPath is where the JSON inputs file is written inside containers.
	inputsPath = "/opt/appstore/inputs.json"
	// permissionsPath is where the JSON permissions file is written inside containers.
	permissionsPath = "/opt/appstore/permissions.json"
)

// hostTmpDir is where temp files are written on the host before pushing
// into containers. We use /var/lib/pve-appstore instead of /tmp because
// the service runs with PrivateTmp=yes — nsenter escapes the mount
// namespace so pct push sees the real filesystem, not the private /tmp.
// A variable only so tests can point it at a temp dir.
var hostTmpDir = "/var/lib/pve-appstore/tmp"


// basePackages are common utilities installed in every container before
// provisioning runs. This prevents individual apps from needing to install
// these basics themselves and avoids "command not found" failures for tools
// that many install scripts assume are present.
var basePackages = []string{
	"curl",
	"wget",
	"gnupg",
	"ca-certificates",
	"zstd",
}

// detectContainerOS probes /etc/os-release inside the container to determine
// the OS family. Returns "alpine", "debian", or "unknown".
func detectContainerOS(ctid int, cm ContainerManager) string {
	result, err := cm.Exec(ctid, []string{"cat", "/etc/os-release"})
	if err != nil || result.ExitCode != 0 {
		return "unknown"
	}
	lower := strings.ToLower(result.Output)
	for _, line := range strings.Split(lower, "\n") {
		if strings.HasPrefix(line, "id=") {
			val := strings.Trim(strings.TrimPrefix(line, "id="), `"' `)
			switch val {
			case "alpine":
				return "alpine"
			case "debian", "ubuntu":
				return "debian"
			}
		}
	}
	return "unknown"
}

// stepInstallBasePackages installs the common base utilities that nearly every
// app needs. Uses apk on Alpine, apt-get on Debian/Ubuntu. This runs once per
// container, before the SDK and provision scripts are pushed.
func stepInstallBasePackages(ctx *installContext) error {
	osFamily := detectContainerOS(ctx.job.CTID, ctx.engine.cm)
	ctx.info("Detected container OS: %s", osFamily)

	if osFamily == "alpine" {
		cmd := append([]string{"apk", "add", "--no-cache"}, basePackages...)
		ctx.info("Installing base packages (apk): %s", strings.Join(basePackages, ", "))
		result, err := ctx.engine.cm.Exec(ctx.job.CTID, cmd)
		if err != nil {
			return fmt.Errorf("installing base packages: %w", err)
		}
		if result.ExitCode != 0 {
			return fmt.Errorf("apk add base packages exited with %d: %s", result.ExitCode, result.Output)
		}
	} else {
		ctx.info("Updating package lists...")
		result, err := ctx.engine.cm.Exec(ctx.job.CTID, []string{"apt-get", "update", "-qq"})
		if err != nil {
			return fmt.Errorf("apt-get update: %w", err)
		}
		if result.ExitCode != 0 {
			ctx.warn("apt-get update exited %d (continuing): %s", result.ExitCode, result.Output)
		}

		cmd := append([]string{"apt-get", "install", "-y", "--no-install-recommends"}, basePackages...)
		ctx.info("Installing base packages (apt): %s", strings.Join(basePackages, ", "))

		// Retry up to 3 times on transient DNS failures
		const maxRetries = 3
		for attempt := 1; attempt <= maxRetries; attempt++ {
			result, err = ctx.engine.cm.Exec(ctx.job.CTID, cmd)
			if err != nil {
				return fmt.Errorf("installing base packages: %w", err)
			}
			if result.ExitCode == 0 {
				break
			}
			if attempt < maxRetries && strings.Contains(result.Output, "Temporary failure resolving") {
				ctx.warn("DNS resolution failed (attempt %d/%d), retrying in 10s...", attempt, maxRetries)
				time.Sleep(10 * time.Second)
				// Re-run apt-get update before retry
				ctx.engine.cm.Exec(ctx.job.CTID, []string{"apt-get", "update", "-qq"})
				continue
			}
			return fmt.Errorf("apt-get install base packages exited with %d: %s", result.ExitCode, result.Output)
		}
	}

	ctx.info("Base packages installed")
	return nil
}

// ensurePython verifies python3 is available in the container.
// If missing, it installs it using the appropriate package manager.
func ensurePython(ctid int, cm ContainerManager) error {
	result, err := cm.Exec(ctid, []string{"which", "python3"})
	if err == nil && result.ExitCode == 0 {
		return nil // python3 already available
	}

	osFamily := detectContainerOS(ctid, cm)
	if osFamily == "alpine" {
		result, err = cm.Exec(ctid, []string{"apk", "add", "--no-cache", "python3"})
	} else {
		// apt-get update already ran in stepInstallBasePackages
		result, err = cm.Exec(ctid, []string{"apt-get", "install", "-y", "python3"})
	}
	if err != nil {
		return fmt.Errorf("installing python3: %w", err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("install python3 exited with %d: %s", result.ExitCode, result.Output)
	}
	return nil
}

// pushSDK extracts the embedded Python SDK into the container.
func pushSDK(ctid int, cm ContainerManager) error {
	// Create the SDK target directory
	cm.Exec(ctid, []string{"mkdir", "-p", sdkTargetDir + "/appstore"})

	// Ensure host tmp dir exists (visible to nsenter/pct push)
	os.MkdirAll(hostTmpDir, 0750)

	return fs.WalkDir(appstoresdk.PythonFS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}

		data, err := appstoresdk.PythonFS.ReadFile(path)
		if err != nil {
			return fmt.Errorf("reading embedded %s: %w", path, err)
		}

		// path is like "python/appstore/base.py"
		// Strip "python/" prefix to get "appstore/base.py"
		rel := strings.TrimPrefix(path, "python/")
		dst := sdkTargetDir + "/" + rel

		// Write to temp file on host, then push into container
		tmpFile, err := os.CreateTemp(hostTmpDir, "sdk-*")
		if err != nil {
			return fmt.Errorf("creating temp file: %w", err)
		}
		tmpPath := tmpFile.Name()
		defer os.Remove(tmpPath)

		if _, err := tmpFile.Write(data); err != nil {
			tmpFile.Close()
			return fmt.Errorf("writing temp file: %w", err)
		}
		tmpFile.Close()

		if err := cm.Push(ctid, tmpPath, dst, "0644"); err != nil {
			return fmt.Errorf("pushing SDK file %s: %w", rel, err)
		}

		return nil
	})
}

// pushInputsJSON writes app inputs as a JSON file inside the container.
func pushInputsJSON(ctid int, cm ContainerManager, inputs map[string]string) error {
	os.MkdirAll(hostTmpDir, 0750)
	data, err := json.Marshal(inputs)
	if err != nil {
		return fmt.Errorf("marshaling inputs: %w", err)
	}

	tmpFile, err := os.CreateTemp(hostTmpDir, "inputs-*.json")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	if _, err := tmpFile.Write(data); err != nil {
		tmpFile.Close()
		return err
	}
	tmpFile.Close()

	return cm.Push(ctid, tmpPath, inputsPath, "0644")
}

// pushPermissionsJSON writes the app's permission allowlist as a JSON file inside the container.
func pushPermissionsJSON(ctid int, cm ContainerManager, perms catalog.PermissionsSpec) error {
	os.MkdirAll(hostTmpDir, 0750)
	// Convert to the JSON structure the Python SDK expects
	permData := map[string][]string{
		"packages":          perms.Packages,
		"pip":               perms.Pip,
		"urls":              perms.URLs,
		"paths":             perms.Paths,
		"services":          perms.Services,
		"users":             perms.Users,
		"commands":          perms.Commands,
		"installer_scripts": perms.InstallerScripts,
		"apt_repos":         perms.AptRepos,
	}
	// Ensure nil slices become empty arrays in JSON
	for k, v := range permData {
		if v == nil {
			permData[k] = []string{}
		}
	}

	data, err := json.Marshal(permData)
	if err != nil {
		return fmt.Errorf("marshaling permissions: %w", err)
	}

	tmpFile, err := os.CreateTemp(hostTmpDir, "perms-*.json")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	if _, err := tmpFile.Write(data); err != nil {
		tmpFile.Close()
		return err
	}
	tmpFile.Close()

	return cm.Push(ctid, tmpPath, permissionsPath, "0644")
}

// pushInputsJSONToPath writes app inputs as a JSON file inside the container at a custom path.
func pushInputsJSONToPath(ctid int, cm ContainerManager, inputs map[string]string, targetPath string) error {
	os.MkdirAll(hostTmpDir, 0750)
	data, err := json.Marshal(inputs)
	if err != nil {
		return fmt.Errorf("marshaling inputs: %w", err)
	}

	tmpFile, err := os.CreateTemp(hostTmpDir, "inputs-*.json")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	if _, err := tmpFile.Write(data); err != nil {
		tmpFile.Close()
		return err
	}
	tmpFile.Close()

	return cm.Push(ctid, tmpPath, targetPath, "0644")
}

// buildProvisionCommand builds the command to run a Python provisioning script
// via the SDK runner. Extra environment variables are passed to the container.
func buildProvisionCommand(scriptName, action string, envVars map[string]string) []string {
	scriptPath := provisionTargetDir + "/" + filepath.Base(scriptName)
	cmd := []string{"env", "PYTHONPATH=" + sdkTargetDir, "PYTHONUNBUFFERED=1"}
	for k, v := range envVars {
		cmd = append(cmd, k+"="+v)
	}
	cmd = append(cmd, "python3", "-u", "-m", "appstore.runner",
		inputsPath, permissionsPath, action, scriptPath)
	return cmd
}

// buildStackProvisionCommand builds a provision command with per-app paths.
func buildStackProvisionCommand(appID, scriptName, action string, envVars map[string]string) []string {
	appProvisionDir := "/opt/appstore/provision/" + appID
	scriptPath := appProvisionDir + "/" + filepath.Base(scriptName)
	appInputsPath := "/opt/appstore/" + appID + "/inputs.json"
	cmd := []string{"env", "PYTHONPATH=" + sdkTargetDir, "PYTHONUNBUFFERED=1"}
	for k, v := range envVars {
		cmd = append(cmd, k+"="+v)
	}
	cmd = append(cmd, "python3", "-u", "-m", "appstore.runner",
		appInputsPath, permissionsPath, action, scriptPath)
	return cmd
}
