package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

func (d *driver) previousMountWriteback(id string) (bool, error) {
	data, err := os.ReadFile(filepath.Join(d.mountRoot, id+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var cfg struct {
		Volume struct{ Writeback bool }
	}
	err = json.Unmarshal(data, &cfg)
	return cfg.Volume.Writeback, err
}

// JuiceFS puts staged blocks under CACHE_DIR/<filesystem UUID>/rawstaging.
// Only inspect staging: raw cache blocks can remain after a successful upload.
func hasStagedWrites(cacheDir string) (bool, error) {
	volumes, err := os.ReadDir(cacheDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	pending := errors.New("staged block found")
	for _, v := range volumes {
		if !v.IsDir() {
			continue
		}
		staging := filepath.Join(cacheDir, v.Name(), "rawstaging")
		err := filepath.WalkDir(staging, func(path string, entry fs.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil // No staging directory, or an upload just removed a block.
			}
			if err != nil {
				return err
			}
			if !entry.IsDir() {
				return pending
			}
			return nil
		})
		if errors.Is(err, pending) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
	return false, nil
}

func waitUntil(ctx context.Context, ready func() (bool, error)) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if ok, err := ready(); ok || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (d *driver) stopWritebackMount(id string, done <-chan error) error {
	mountpoint := filepath.Join(d.mountRoot, id)
	cacheDir := filepath.Join(d.cacheRoot, id)
	ctx, cancel := context.WithTimeout(context.Background(), d.writebackTimeout)
	defer cancel()
	mounts := d.mountSystem()
	err := waitUntil(ctx, func() (bool, error) {
		mounted, err := mounts.Mounted(mountpoint)
		if err != nil {
			return false, err
		}
		pending, err := hasStagedWrites(cacheDir)
		if err != nil {
			return false, err
		}
		if pending && !mounted {
			return false, fmt.Errorf("staged writes remain in %s without a mounted client to upload them", cacheDir)
		}
		return !pending, nil
	})
	if err != nil {
		return fmt.Errorf("flush JuiceFS mount %s: %w", mountpoint, err)
	}
	if mounted, err := mounts.Mounted(mountpoint); err != nil {
		return err
	} else if mounted {
		// A regular unmount refuses a busy mount. Do not send SIGTERM:
		// JuiceFS handles it by lazily detaching the filesystem.
		if err := mounts.Unmount(mountpoint); err != nil {
			return fmt.Errorf("unmount JuiceFS mount %s: %w", mountpoint, err)
		}
	}
	if done != nil {
		select {
		case err := <-done:
			if err != nil {
				return fmt.Errorf("JuiceFS client for %s exited: %w", mountpoint, err)
			}
		case <-ctx.Done():
			return fmt.Errorf("wait for JuiceFS client for %s: %w", mountpoint, ctx.Err())
		}
	}
	if pending, err := hasStagedWrites(cacheDir); err != nil {
		return err
	} else if pending {
		return fmt.Errorf("staged writes remain in %s after unmount", cacheDir)
	}
	return nil
}

func (d *driver) drain() error {
	if !d.writeback {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), d.writebackTimeout)
	defer cancel()
	// BOSH runs this alongside the rep drain. Keep serving the rep's unmount
	// requests; its container teardown must happen before the final flush.
	var waiting string
	if err := waitUntil(ctx, func() (bool, error) {
		ids := map[string]bool{}
		for _, root := range []string{d.mountRoot, d.cacheRoot} {
			entries, err := os.ReadDir(root)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return false, err
			}
			for _, entry := range entries {
				if entry.IsDir() && validID(entry.Name()) {
					ids[entry.Name()] = true
				}
			}
		}
		for id := range ids {
			waiting = id
			mounted, err := d.mountSystem().Mounted(filepath.Join(d.mountRoot, id))
			if err != nil || mounted {
				return false, err
			}
			pending, err := hasStagedWrites(filepath.Join(d.cacheRoot, id))
			if err != nil || pending {
				return false, err
			}
		}
		return true, nil
	}); err != nil {
		return fmt.Errorf("drain JuiceFS: waiting for volume %s to unmount with no staged writes: %w", waiting, err)
	}
	return nil
}
