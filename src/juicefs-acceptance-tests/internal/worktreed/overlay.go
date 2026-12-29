package worktreed

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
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
	state := filepath.Join(o.UpperRoot, filepath.Base(target))
	record := filepath.Join(state, "checkout.json")
	if b, err := os.ReadFile(record); err == nil {
		var previous identity
		if json.Unmarshal(b, &previous) != nil || previous != id {
			return errors.New("workspace revision conflicts with existing upper")
		}
	} else if !os.IsNotExist(err) {
		return err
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
	for _, dir := range []string{target, filepath.Join(state, "upper"), filepath.Join(state, "work")} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	if _, err := os.Stat(record); os.IsNotExist(err) {
		b, _ := json.Marshal(id)
		if err := os.WriteFile(record+".tmp", b, 0600); err != nil {
			return err
		}
		if err := os.Rename(record+".tmp", record); err != nil {
			return err
		}
	}
	options := "allow_other,lowerdir=" + seed + ",upperdir=" + filepath.Join(state, "upper") + ",workdir=" + filepath.Join(state, "work")
	if o.UID != nil {
		options += ",uidmapping=0:" + strconv.Itoa(*o.UID) + ":1,gidmapping=0:" + strconv.Itoa(*o.UID) + ":1"
	}
	cmd := exec.CommandContext(ctx, o.Binary, "-o", options, target)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("mount worktree: %w", err)
	}
	o.mounts = append(o.mounts, target)
	return nil
}

func (o *Overlay) Close() {
	for i := len(o.mounts) - 1; i >= 0; i-- {
		_ = syscall.Unmount(o.mounts[i], 0)
	}
}
