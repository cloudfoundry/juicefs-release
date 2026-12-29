package worktreed

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// Overlay keeps checked out bases local and persists per-worktree changes and
// revision records on the paired JuiceFS mount. Each instance has one writer.
type Overlay struct {
	Git                         Git
	SeedRoot, UpperRoot, Binary string
	UID                         *int
	mounts                      []string
}

type identity struct{ Repository, Revision string }

func (o *Overlay) Checkout(ctx context.Context, repo, sha, target string, credential CredentialRecord) error {
	id := identity{repo, sha}
	name := filepath.Base(target)
	if !workspaceName.MatchString(name) {
		return errors.New("invalid worktree name")
	}
	volume, err := os.OpenRoot(filepath.Dir(o.UpperRoot))
	if err != nil {
		return err
	}
	defer volume.Close()
	upperRoot, err := stateDirectory(volume, filepath.Base(o.UpperRoot))
	if err != nil {
		return err
	}
	defer upperRoot.Close()
	state, err := stateDirectory(upperRoot, name)
	if err != nil {
		return err
	}
	defer state.Close()
	const record = "checkout.json"
	newRecord := false
	if info, err := state.Lstat(record); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("worktree checkout record is not a regular file")
		}
		b, err := state.ReadFile(record)
		if err != nil {
			return err
		}
		var previous identity
		if json.Unmarshal(b, &previous) != nil || previous != id {
			return errors.New("workspace revision conflicts with existing upper")
		}
	} else if !os.IsNotExist(err) {
		return err
	} else {
		newRecord = true
	}
	for _, mount := range o.mounts {
		if mount == target {
			return nil
		}
	}
	seed := filepath.Join(o.SeedRoot, fmt.Sprintf("%x", sha256.Sum256([]byte(repo+"\x00"+sha))))
	if _, err := os.Stat(seed); os.IsNotExist(err) {
		if err := o.Git.Checkout(ctx, repo, sha, seed, credential); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	upper, err := stateDirectory(state, "upper")
	if err != nil {
		return err
	}
	defer upper.Close()
	work, err := stateDirectory(state, "work")
	if err != nil {
		return err
	}
	defer work.Close()
	if err := os.MkdirAll(target, 0755); err != nil {
		return err
	}
	if newRecord {
		if err := writeIdentity(state, record, id); err != nil {
			return err
		}
	}
	// Pass opened directories to the mount helper rather than reopening the
	// original names after validation.
	upperFD, err := upper.Open(".")
	if err != nil {
		return err
	}
	defer upperFD.Close()
	workFD, err := work.Open(".")
	if err != nil {
		return err
	}
	defer workFD.Close()
	options := "allow_other,lowerdir=" + seed + ",upperdir=/proc/self/fd/3,workdir=/proc/self/fd/4"
	if o.UID != nil {
		options += ",uidmapping=0:" + strconv.Itoa(*o.UID) + ":1,gidmapping=0:" + strconv.Itoa(*o.UID) + ":1"
	}
	cmd := exec.CommandContext(ctx, o.Binary, "-o", options, target)
	cmd.ExtraFiles = []*os.File{upperFD, workFD}
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("mount worktree: %w", err)
	}
	o.mounts = append(o.mounts, target)
	return nil
}

func stateDirectory(parent *os.Root, name string) (*os.Root, error) {
	if err := parent.Mkdir(name, 0755); err != nil && !os.IsExist(err) {
		return nil, err
	}
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("worktree state %q must be a directory, not a symlink", name)
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		root.Close()
		return nil, fmt.Errorf("worktree state %q changed while opening", name)
	}
	return root, nil
}

func writeIdentity(state *os.Root, record string, id identity) error {
	tmp := record + ".tmp-" + rand.Text()
	f, err := state.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer state.Remove(tmp)
	if err := errors.Join(json.NewEncoder(f).Encode(id), f.Close()); err != nil {
		return err
	}
	return state.Rename(tmp, record)
}

func (o *Overlay) Close() error {
	return o.closeMounts(syscall.Unmount, func() { time.Sleep(250 * time.Millisecond) })
}

func (o *Overlay) closeMounts(unmount func(string, int) error, retry func()) error {
	for len(o.mounts) > 0 {
		var errs error
		for i := len(o.mounts) - 1; i >= 0; i-- {
			path := o.mounts[i]
			err := unmount(path, 0)
			switch {
			case err == nil, errors.Is(err, syscall.EINVAL), errors.Is(err, syscall.ENOENT):
				o.mounts = append(o.mounts[:i], o.mounts[i+1:]...)
			case errors.Is(err, syscall.EBUSY), errors.Is(err, syscall.EINTR):
				// Diego may still be releasing its bind mounts. Keep serving FUSE.
			default:
				errs = errors.Join(errs, fmt.Errorf("unmount worktree %s: %w", path, err))
			}
		}
		if errs != nil {
			return errs
		}
		if len(o.mounts) > 0 {
			retry()
		}
	}
	return nil
}
