package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cloudfoundry/juicefs-release/src/cf-volume-driver/internal/process"
)

const (
	driverName  = "juicefs-volume-driver"
	launcherBin = "/var/vcap/packages/juicefs-launcher/bin/juicefs-launcher"
)

type volume struct {
	Subdir         string `json:"subdir"`
	Mountpoint     string `json:"mountpoint,omitempty"`
	MountCount     int    `json:"mount_count,omitempty"`
	cmd            process.Process
	done           chan error
	unmounting     bool
	unpublished    bool // A ready writeback client whose Mount response has not been published.
	workspace      *workspaceProcess
	workspaceMount string
}

type driver struct {
	mu                   sync.Mutex
	volumes              map[string]*volume
	statePath            string
	configPath           string
	mountRoot            string
	cacheRoot            string
	baseConfig           map[string]any
	stop                 chan struct{}
	processes            process.Factory
	mounts               process.Mounts
	shutdownTimeout      time.Duration
	writeback            bool
	writebackTimeout     time.Duration
	worktreeRepositories map[string]string
}

type createRequest struct {
	Name string         `json:"Name"`
	Opts map[string]any `json:"Opts"`
}

type nameRequest struct {
	Name string `json:"Name"`
}

type mountResponse struct {
	Err        string `json:"Err"`
	Mountpoint string `json:"Mountpoint,omitempty"`
}

type errorResponse struct {
	Err string `json:"Err"`
}

type activateResponse struct {
	Implements []string `json:"Implements"`
}

type volumeInfo struct {
	Name       string `json:"Name"`
	Mountpoint string `json:"Mountpoint,omitempty"`
	MountCount int    `json:"MountCount,omitempty"`
}

type listResponse struct {
	Err     string       `json:"Err"`
	Volumes []volumeInfo `json:"Volumes"`
}

type getResponse struct {
	Err    string     `json:"Err"`
	Volume volumeInfo `json:"Volume"`
}

func main() {
	baseConfigPath := os.Getenv("JUICEFS_DRIVER_CONFIG")
	if len(os.Args) == 5 && os.Args[1] == "--mount" {
		if err := mountWithOverrides(os.Args[2], os.Args[3], os.Args[4]); err != nil {
			log.Fatal(err)
		}
		return
	}
	drain := len(os.Args) == 2 && os.Args[1] == "--drain"
	if len(os.Args) != 1 && !drain {
		log.Fatalf("usage: cf-volume-driver [--drain | --mount CONFIG.json MOUNTPOINT CACHEDIR]")
	}
	if baseConfigPath == "" {
		baseConfigPath = "/var/vcap/jobs/juicefs-volume-driver/config/config.json"
	}
	d, err := configuredDriver(baseConfigPath, "/var/vcap/data/juicefs-volume-driver/state.json")
	if err != nil {
		log.Fatal(err)
	}
	if drain {
		if err := d.drain(); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := d.load(); err != nil {
		log.Fatal("restore driver state:", err)
	}
	if err := d.register(); err != nil {
		log.Fatal("register driver:", err)
	}
	if err := d.recoverMounts(); err != nil {
		log.Fatal("recover mounts:", err)
	}
	mux := d.routes()

	addr := os.Getenv("JUICEFS_DRIVER_ADDR")
	if addr == "" {
		addr = "127.0.0.1:7591"
	}
	server := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	serverErr := make(chan error, 1)
	go func() { serverErr <- server.ListenAndServe() }()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	select {
	case err = <-serverErr:
		if !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case <-signals:
		close(d.stop)
		// Keep accepting final Unmount requests until Diego has stopped the
		// writers. Detaching a host mount does not revoke app bind mounts.
		if d.writeback {
			// Synchronize with any Mount request that passed the stop check.
			d.mu.Lock()
			d.mu.Unlock()
			for {
				if err := d.drain(); err == nil {
					break
				} else {
					log.Printf("shutdown incomplete; retrying: %v", err)
					time.Sleep(time.Second)
				}
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_ = server.Shutdown(ctx)
		cancel()
	}
	// Do not let a failed flush terminate the driver and orphan the mount.
	for {
		if err := d.unmountAll(); err != nil {
			log.Printf("shutdown incomplete; retrying: %v", err)
			time.Sleep(time.Second)
			continue
		}
		break
	}
}

func configuredDriver(configPath, statePath string) (*driver, error) {
	contents, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("read driver config: %w", err)
	}
	var cfg map[string]any
	if err = json.Unmarshal(contents, &cfg); err != nil {
		return nil, fmt.Errorf("parse driver config: %w", err)
	}
	volumeConfig, ok := cfg["volume"].(map[string]any)
	if !ok {
		return nil, errors.New("driver config has no volume object")
	}
	mountRoot, _ := volumeConfig["mountPoint"].(string)
	cacheRoot, _ := volumeConfig["cacheDir"].(string)
	if mountRoot == "" || cacheRoot == "" {
		return nil, errors.New("driver mount and cache paths are required")
	}
	writeback, ok := volumeConfig["writeback"].(bool)
	if volumeConfig["writeback"] != nil && !ok {
		return nil, errors.New("volume.writeback must be a boolean")
	}
	if writeback && (!filepath.IsAbs(cacheRoot) || strings.ContainsAny(cacheRoot, ":,")) {
		return nil, errors.New("writeback requires a single absolute cache directory")
	}
	timeout := 300 * time.Second
	if raw, exists := cfg["writebackTimeoutSeconds"]; exists {
		seconds, ok := raw.(float64)
		if !ok || seconds < 1 || seconds > 86400 || seconds != float64(int(seconds)) {
			return nil, errors.New("writebackTimeoutSeconds must be an integer between 1 and 86400")
		}
		timeout = time.Duration(seconds) * time.Second
	}
	repositories := map[string]string{}
	if raw, ok := cfg["worktreeRepositories"].(map[string]any); ok {
		for key, value := range raw {
			if repo, ok := value.(string); ok {
				repositories[key] = repo
			} else {
				return nil, errors.New("worktree repository URL must be a string")
			}
		}
	}
	return &driver{volumes: map[string]*volume{}, statePath: statePath, configPath: configPath, mountRoot: mountRoot, cacheRoot: cacheRoot, baseConfig: cfg, stop: make(chan struct{}), writeback: writeback, writebackTimeout: timeout, worktreeRepositories: repositories}, nil
}

func (d *driver) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /Plugin.Activate", func(w http.ResponseWriter, _ *http.Request) {
		write(w, activateResponse{Implements: []string{"VolumeDriver"}})
	})
	mux.HandleFunc("POST /VolumeDriver.Create", d.handleCreate)
	mux.HandleFunc("POST /VolumeDriver.Remove", d.handleRemove)
	mux.HandleFunc("POST /VolumeDriver.Mount", d.handleMount)
	mux.HandleFunc("POST /VolumeDriver.Unmount", d.handleUnmount)
	mux.HandleFunc("POST /VolumeDriver.Get", d.handleGet)
	mux.HandleFunc("POST /VolumeDriver.Path", d.handlePath)
	mux.HandleFunc("POST /VolumeDriver.List", d.handleList)
	mux.HandleFunc("POST /VolumeDriver.Capabilities", func(w http.ResponseWriter, _ *http.Request) {
		write(w, map[string]any{"Capabilities": map[string]string{"Scope": "local"}})
	})

	return mux
}

func mountWithOverrides(configPath, mountpoint, cacheDir string) error {
	path, cleanup, err := writeMountOverride(configPath, mountpoint, cacheDir)
	if err != nil {
		return err
	}
	defer cleanup()
	return runJuiceFSMount(path)
}

func writeMountOverride(configPath, mountpoint, cacheDir string) (string, func(), error) {
	contents, err := os.ReadFile(configPath)
	if err != nil {
		return "", nil, err
	}
	var config map[string]any
	if err := json.Unmarshal(contents, &config); err != nil {
		return "", nil, err
	}
	volumeConfig, ok := config["volume"].(map[string]any)
	if !ok {
		return "", nil, errors.New("mount config has no volume object")
	}
	volumeConfig["mountPoint"], volumeConfig["cacheDir"] = mountpoint, cacheDir
	encoded, err := json.Marshal(config)
	if err != nil {
		return "", nil, err
	}
	tmp, err := os.CreateTemp("", "juicefs-mount-*.json")
	if err != nil {
		return "", nil, err
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return "", nil, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return "", nil, err
	}
	return tmp.Name(), func() { _ = os.Remove(tmp.Name()) }, nil
}

func runJuiceFSMount(configPath string) error {
	cmd := exec.Command(launcherBin, "mount", configPath)
	cmd.Env = os.Environ()
	return runCommandUntilSignal(cmd)
}

func runCommandUntilSignal(cmd *exec.Cmd) error {
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case sig := <-signals:
		_ = cmd.Process.Signal(sig)
		return <-done
	}
}

func (d *driver) register() error {
	return registerDriver("/var/vcap/data/voldrivers")
}

func registerDriver(dir string) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	spec, err := json.Marshal(map[string]any{"Name": driverName, "Addr": "http://127.0.0.1:7591", "UniqueVolumeIds": false})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, driverName+".json"), spec, 0644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, driverName+".spec"), []byte("http://127.0.0.1:7591"), 0644)
}

func (d *driver) load() error {
	if err := os.MkdirAll(filepath.Dir(d.statePath), 0750); err != nil {
		return err
	}
	contents, err := os.ReadFile(d.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var persisted map[string]string
	if err := json.Unmarshal(contents, &persisted); err != nil {
		return err
	}
	for id, subdir := range persisted {
		if !validID(id) || !validSubdir(subdir, id) {
			continue
		}
		d.volumes[id] = &volume{Subdir: subdir}
	}
	return nil
}

func (d *driver) recoverMounts() error {
	for id, v := range d.volumes {
		if stale, err := isMounted(filepath.Join(workspaceRoot(id), "view")); err != nil {
			return err
		} else if stale {
			return fmt.Errorf("recover workspace %s: stale shared mount; stop old writers and unmount first", id)
		}
		mounted, err := d.mountSystem().Mounted(filepath.Join(d.mountRoot, id))
		if err != nil {
			return err
		}
		if mounted {
			previousWriteback, err := d.previousMountWriteback(id)
			if err != nil {
				return fmt.Errorf("recover JuiceFS mount %s: %w", id, err)
			}
			if d.writeback || previousWriteback {
				return fmt.Errorf("recover JuiceFS mount %s: previous client may still have writers; stop them and flush the mount first", id)
			}
			if pending, err := hasStagedWrites(filepath.Join(d.cacheRoot, id)); err != nil || pending {
				return fmt.Errorf("recover JuiceFS mount %s: check for staged writes before unmounting (scan error: %v)", id, err)
			}
			// A cell reboot or driver restart may leave mountinfo state while the
			// old process is gone. Do not invent a live refcount; future Mount
			// calls below will create a fresh foreground client after cleanup.
			if err := d.mountSystem().Unmount(filepath.Join(d.mountRoot, id)); err != nil {
				return fmt.Errorf("recover stale JuiceFS mount %s: %w", id, err)
			}
		}
		v.MountCount = 0
		v.Mountpoint = ""
	}
	return d.save()
}

func (d *driver) save() error {
	if err := os.MkdirAll(filepath.Dir(d.statePath), 0750); err != nil {
		return err
	}
	persisted := make(map[string]string, len(d.volumes))
	for id, v := range d.volumes {
		persisted[id] = v.Subdir
	}
	contents, err := json.Marshal(persisted)
	if err != nil {
		return err
	}
	tmp := d.statePath + ".tmp"
	if err := os.WriteFile(tmp, contents, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, d.statePath)
}

func (d *driver) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req createRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !validID(req.Name) {
		write(w, errorResponse{Err: "invalid volume id"})
		return
	}
	subdir, ok := req.Opts["subdir"].(string)
	if !ok || !validSubdir(subdir, req.Name) {
		write(w, errorResponse{Err: "mount_config must contain a subdir matching the volume id"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if existing := d.volumes[req.Name]; existing != nil && existing.Subdir != subdir {
		write(w, errorResponse{Err: "volume id already has different configuration"})
		return
	}
	if d.volumes[req.Name] == nil {
		d.volumes[req.Name] = &volume{Subdir: subdir}
	}
	if d.volumes[req.Name].MountCount == 0 {
		d.volumes[req.Name].workspaceMount = ""
	}
	if mount, ok := req.Opts["worktreeMount"].(string); ok {
		if !filepath.IsAbs(mount) || filepath.Clean(mount) != mount || len(d.worktreeRepositories) == 0 || d.writeback {
			write(w, errorResponse{Err: "worktree mount is not enabled or incompatible with writeback"})
			return
		}
		if d.volumes[req.Name].MountCount > 0 {
			write(w, errorResponse{Err: "worktree volume already has a writer on this cell"})
			return
		}
		d.volumes[req.Name].workspaceMount = mount
	}
	if err := d.save(); err != nil {
		write(w, errorResponse{Err: err.Error()})
		return
	}
	write(w, errorResponse{})
}

func (d *driver) handleMount(w http.ResponseWriter, r *http.Request) {
	var req nameRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !validID(req.Name) {
		write(w, mountResponse{Err: "invalid volume id"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	v := d.volumes[req.Name]
	select {
	case <-d.stop:
		write(w, mountResponse{Err: "driver shutting down"})
		return
	default:
	}
	if v != nil && v.unmounting {
		write(w, mountResponse{Err: "volume is being unmounted; retry later"})
		return
	}
	if v == nil {
		write(w, mountResponse{Err: "volume must be created before it is mounted"})
		return
	}
	if v.MountCount > 0 && v.cmd == nil {
		write(w, mountResponse{Err: "volume has positive reference count but no mount process; unmount before retrying"})
		return
	}
	if (v.MountCount > 0 || v.unpublished) && v.cmd != nil {
		if v.workspace != nil {
			write(w, mountResponse{Err: "worktree volume already has a writer on this cell"})
			return
		}
		select {
		case err := <-v.done:
			if d.writeback {
				write(w, mountResponse{Err: fmt.Sprintf("previous JuiceFS mount exited (%v); unmount before retrying", err)})
				return
			}
			v.cmd = nil
			v.done = nil
			if err != nil {
				write(w, mountResponse{Err: fmt.Sprintf("previous mount exited: %v", err)})
				return
			}
		default:
			v.MountCount++
			if err := d.save(); err != nil {
				v.MountCount--
				write(w, mountResponse{Err: err.Error()})
				return
			}
			if v.unpublished {
				v.Mountpoint = filepath.Join(d.mountRoot, req.Name)
				v.unpublished = false
			}
			write(w, mountResponse{Mountpoint: v.Mountpoint})
			return
		}
	}

	mountpoint := filepath.Join(d.mountRoot, req.Name)
	cache := filepath.Join(d.cacheRoot, req.Name)
	if !d.writeback {
		if pending, err := hasStagedWrites(cache); err != nil || pending {
			write(w, mountResponse{Err: fmt.Sprintf("cannot mount without writeback: check staged writes in %s (scan error: %v)", cache, err)})
			return
		}
	}
	if err := os.MkdirAll(mountpoint, 0755); err != nil {
		write(w, mountResponse{Err: err.Error()})
		return
	}
	if err := os.MkdirAll(cache, 0700); err != nil {
		write(w, mountResponse{Err: err.Error()})
		return
	}
	if err := d.writeMountConfig(req.Name, v.Subdir, mountpoint, cache); err != nil {
		write(w, mountResponse{Err: err.Error()})
		return
	}
	configPath, cleanupConfig, err := writeMountOverride(filepath.Join(d.mountRoot, req.Name+".json"), mountpoint, cache)
	if err != nil {
		write(w, mountResponse{Err: err.Error()})
		return
	}
	factory := d.processes
	if factory == nil {
		factory = process.FactoryImpl{}
	}
	cmd := factory.New(launcherBin, "mount", configPath)
	if err := cmd.Start(); err != nil {
		cleanupConfig()
		write(w, mountResponse{Err: err.Error()})
		return
	}
	v.cmd = cmd
	v.done = make(chan error, 1)
	go func(done chan error) {
		defer close(done)
		err := cmd.Wait()
		cleanupConfig()
		done <- err
	}(v.done)
	if err := d.waitMounted(mountpoint, v.done, 15*time.Second); err != nil {
		_ = cmd.Signal(syscall.SIGTERM)
		write(w, mountResponse{Err: err.Error()})
		return
	}
	if err := d.save(); err != nil {
		// The mount has not been handed out, but it may be uploading blocks
		// recovered from a previous client. Keep it alive for a retry.
		if d.writeback {
			v.unpublished = true
		} else {
			_ = cmd.Signal(syscall.SIGTERM)
		}
		write(w, mountResponse{Err: err.Error()})
		return
	}
	v.Mountpoint, v.MountCount = mountpoint, 1
	if v.workspaceMount != "" {
		wproc, err := d.startWorkspace(req.Name, mountpoint, v.workspaceMount)
		if err != nil {
			_ = cmd.Signal(syscall.SIGTERM)
			<-v.done
			v.cmd, v.done, v.MountCount, v.Mountpoint = nil, nil, 0, ""
			write(w, mountResponse{Err: err.Error()})
			return
		}
		v.workspace = wproc
		v.Mountpoint = wproc.view
	}
	write(w, mountResponse{Mountpoint: v.Mountpoint})
}

func (d *driver) handleUnmount(w http.ResponseWriter, r *http.Request) {
	var req nameRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !validID(req.Name) {
		write(w, errorResponse{Err: "invalid volume id"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	v := d.volumes[req.Name]
	if v == nil {
		write(w, errorResponse{})
		return
	}
	if v.MountCount <= 0 && !v.unpublished {
		write(w, errorResponse{})
		return
	}
	if v.unmounting {
		write(w, errorResponse{Err: "volume is being unmounted; retry later"})
		return
	}
	if v.MountCount > 1 {
		v.MountCount--
		if err := d.save(); err != nil {
			v.MountCount++
			write(w, errorResponse{Err: err.Error()})
			return
		}
		write(w, errorResponse{})
		return
	}
	if err := v.stopWorkspace(); err != nil {
		write(w, errorResponse{Err: err.Error()})
		return
	}
	if d.writeback {
		v.unmounting = true
		d.mu.Unlock()
		err := d.stopWritebackMount(req.Name, v.done)
		d.mu.Lock()
		v.unmounting = false
		if err != nil {
			write(w, errorResponse{Err: err.Error()})
			return
		}
	} else if v.cmd != nil {
		_ = v.cmd.Signal(syscall.SIGTERM)
		select {
		case <-v.done:
		case <-time.After(d.processShutdownTimeout()):
			_ = v.cmd.Kill()
			<-v.done
		}
	}
	v.cmd, v.done, v.MountCount, v.Mountpoint = nil, nil, 0, ""
	v.unpublished = false
	if err := d.save(); err != nil {
		write(w, errorResponse{Err: err.Error()})
		return
	}
	write(w, errorResponse{})
}

func (d *driver) handleRemove(w http.ResponseWriter, r *http.Request) {
	var req nameRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !validID(req.Name) {
		write(w, errorResponse{Err: "invalid volume id"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	v := d.volumes[req.Name]
	if v == nil {
		write(w, errorResponse{})
		return
	}
	if v.MountCount > 0 || v.unmounting || v.unpublished {
		write(w, errorResponse{Err: "cannot remove a mounted volume"})
		return
	}
	if d.writeback {
		if pending, err := hasStagedWrites(filepath.Join(d.cacheRoot, req.Name)); err != nil || pending {
			write(w, errorResponse{Err: fmt.Sprintf("cannot remove volume with unverified staged writes (scan error: %v)", err)})
			return
		}
	}
	delete(d.volumes, req.Name)
	if err := d.save(); err != nil {
		d.volumes[req.Name] = v
		write(w, errorResponse{Err: err.Error()})
		return
	}
	write(w, errorResponse{})
}

func (d *driver) unmountAll() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	var errs error
	ids := make([]string, 0, len(d.volumes))
	for id := range d.volumes {
		ids = append(ids, id)
	}
	for _, id := range ids {
		v := d.volumes[id]
		if v == nil {
			continue
		}
		if v.unmounting {
			errs = errors.Join(errs, fmt.Errorf("volume %s still unmounting", id))
			continue
		}
		if v.cmd == nil && !d.writeback {
			continue
		}
		if err := v.stopWorkspace(); err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		if d.writeback {
			v.unmounting = true
			d.mu.Unlock()
			err := d.stopWritebackMount(id, v.done)
			d.mu.Lock()
			v.unmounting = false
			if err != nil {
				errs = errors.Join(errs, err)
				continue
			}
		} else {
			_ = v.cmd.Signal(syscall.SIGTERM)
			select {
			case <-v.done:
			case <-time.After(d.processShutdownTimeout()):
				_ = v.cmd.Kill()
				<-v.done
			}
		}
		v.cmd, v.done, v.MountCount, v.Mountpoint = nil, nil, 0, ""
		v.unpublished = false
	}
	return errors.Join(errs, d.save())
}

func (d *driver) handleGet(w http.ResponseWriter, r *http.Request) {
	var req nameRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !validID(req.Name) {
		write(w, getResponse{Err: "invalid volume id"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	v := d.volumes[req.Name]
	if v == nil {
		write(w, getResponse{Err: "volume not found"})
		return
	}
	write(w, getResponse{Volume: volumeInfo{Name: req.Name, Mountpoint: v.Mountpoint, MountCount: v.MountCount}})
}

func (d *driver) handlePath(w http.ResponseWriter, r *http.Request) {
	var req nameRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !validID(req.Name) {
		write(w, mountResponse{Err: "invalid volume id"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	v := d.volumes[req.Name]
	if v == nil || v.Mountpoint == "" {
		write(w, mountResponse{Err: "volume is not mounted"})
		return
	}
	if v.unmounting {
		write(w, mountResponse{Err: "volume is being unmounted; retry later"})
		return
	}
	write(w, mountResponse{Mountpoint: v.Mountpoint})
}

func (d *driver) handleList(w http.ResponseWriter, _ *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	resp := listResponse{Volumes: []volumeInfo{}}
	for id, v := range d.volumes {
		resp.Volumes = append(resp.Volumes, volumeInfo{Name: id, Mountpoint: v.Mountpoint, MountCount: v.MountCount})
	}
	write(w, resp)
}

func (d *driver) writeMountConfig(id, subdir, mountpoint, cache string) error {
	if err := os.MkdirAll(d.mountRoot, 0750); err != nil {
		return err
	}
	config := make(map[string]any, len(d.baseConfig))
	for key, value := range d.baseConfig {
		config[key] = value
	}
	baseVolumeConfig, ok := d.baseConfig["volume"].(map[string]any)
	if !ok {
		return errors.New("base JuiceFS config has no volume object")
	}
	volumeConfig := make(map[string]any, len(baseVolumeConfig))
	for key, value := range baseVolumeConfig {
		volumeConfig[key] = value
	}
	config["volume"] = volumeConfig
	volumeConfig["subdir"] = subdir
	volumeConfig["mountPoint"] = mountpoint
	volumeConfig["cacheDir"] = cache
	path := filepath.Join(d.mountRoot, id+".json")
	encoded, err := json.Marshal(config)
	if err != nil {
		return err
	}
	return os.WriteFile(path, encoded, 0600)
}

type hostMounts struct{}

func (d *driver) processShutdownTimeout() time.Duration {
	if d.shutdownTimeout > 0 {
		return d.shutdownTimeout
	}
	return 30 * time.Second
}

func (hostMounts) Mounted(path string) (bool, error) { return isMounted(path) }
func (hostMounts) Unmount(path string) error         { return syscall.Unmount(path, 0) }

func (d *driver) mountSystem() process.Mounts {
	if d.mounts != nil {
		return d.mounts
	}
	return hostMounts{}
}

func (d *driver) waitMounted(mountpoint string, done <-chan error, timeout time.Duration) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		mounted, err := d.mountSystem().Mounted(mountpoint)
		if err != nil {
			return err
		}
		if mounted {
			return nil
		}
		select {
		case <-d.stop:
			return errors.New("driver shutting down")
		case err := <-done:
			if err == nil {
				return errors.New("JuiceFS mount process exited before mounting")
			}
			return fmt.Errorf("JuiceFS mount failed: %w", err)
		case <-deadline.C:
			return errors.New("timed out waiting for JuiceFS mount")
		case <-ticker.C:
		}
	}
}

func isMounted(mountpoint string) (bool, error) {
	contents, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(contents), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 4 && fields[4] == mountpoint {
			return true, nil
		}
	}
	return false, nil
}

func validID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, r := range id {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if r != '-' {
				return false
			}
			continue
		}
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

func validSubdir(subdir, id string) bool {
	return subdir == "/cf-volumes/"+id
}

func write(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
