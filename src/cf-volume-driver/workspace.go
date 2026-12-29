package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

const worktreePackage = "/var/vcap/packages/worktreed"

type workspaceProcess struct {
	view string
	cmd  *exec.Cmd
	done chan struct{}
}

func (d *driver) startWorkspace(id, volume, clientRoot string) (_ *workspaceProcess, err error) {
	if len(d.worktreeRepositories) == 0 || d.writeback {
		return nil, errors.New("worktrees require an allowlist and synchronous volume writes")
	}
	// Limit the Unix socket path length, independent of configured mount roots.
	base := workspaceRoot(id)
	view := filepath.Join(base, "view")
	for _, dir := range []string{view, filepath.Join(view, "trees"), filepath.Join(volume, ".worktrees")} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, err
		}
	}
	if err := syscall.Mount(view, view, "", syscall.MS_BIND, ""); err != nil {
		return nil, err
	}
	w := &workspaceProcess{view: view}
	defer func() {
		if err != nil {
			_ = w.stop()
		}
	}()
	if err := syscall.Mount("", view, "", syscall.MS_SHARED, ""); err != nil {
		return nil, err
	}
	socket := filepath.Join(view, "mcp.sock")
	if err := os.Remove(socket); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	ca := ""
	if _, err := os.Stat("/var/vcap/jobs/juicefs-volume-driver/config/webdav-ca.crt"); err == nil {
		ca = "/var/vcap/jobs/juicefs-volume-driver/config/webdav-ca.crt"
	}
	config, err := json.Marshal(map[string]any{"root": filepath.Join(view, "trees"), "socket": socket, "clientRoot": clientRoot, "socketUID": 2000, "caFile": ca, "repositories": d.worktreeRepositories, "upperRoot": filepath.Join(volume, ".worktrees"), "seedRoot": filepath.Join(base, "seeds"), "overlayBin": worktreePackage + "/bin/fuse-overlayfs"})
	if err != nil {
		return nil, err
	}
	path := filepath.Join(base, "config.json")
	if err := os.WriteFile(path, config, 0600); err != nil {
		return nil, err
	}
	cmd := exec.Command(worktreePackage+"/bin/worktreed", path)
	cmd.Env = append(os.Environ(), "PATH="+worktreePackage+"/git/usr/bin:/usr/sbin:/usr/bin:/sbin:/bin", "GIT_EXEC_PATH="+worktreePackage+"/git/usr/lib/git-core")
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	w.cmd, w.done = cmd, make(chan struct{})
	go func() { _ = cmd.Wait(); close(w.done) }()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		if info, err := os.Stat(socket); err == nil && info.Mode()&os.ModeSocket != 0 {
			if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Uid == 2000 {
				return w, nil
			}
		}
		select {
		case <-w.done:
			return nil, errors.New("worktree daemon exited before publishing its socket")
		default:
		}
	}
	return nil, errors.New("timed out waiting for the worktree socket")
}

func workspaceRoot(id string) string { return filepath.Join("/var/vcap/data/wt", id) }

func (w *workspaceProcess) stop() error {
	if w.cmd != nil {
		_ = w.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-w.done:
			w.cmd = nil
		case <-time.After(10 * time.Second):
			return errors.New("worktree daemon is still stopping")
		}
	}
	if err := syscall.Unmount(w.view, 0); err != nil && !errors.Is(err, syscall.EINVAL) {
		return fmt.Errorf("unmount worktree view: %w", err)
	}
	return nil
}

func (v *volume) stopWorkspace() error {
	if v.workspace == nil {
		return nil
	}
	if err := v.workspace.stop(); err != nil {
		return err
	}
	v.workspace = nil
	return nil
}
