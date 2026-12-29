package worktreed

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

func TestOverlayShutdownRetriesBusyChildren(t *testing.T) {
	o := Overlay{mounts: []string{"first", "second"}}
	var calls []string
	err := o.closeMounts(func(path string, _ int) error {
		calls = append(calls, path)
		switch len(calls) {
		case 1:
			return syscall.EBUSY
		case 2:
			return nil
		case 3:
			return syscall.EPERM
		default:
			return nil
		}
	}, func() {})
	if !errors.Is(err, syscall.EPERM) || fmt.Sprint(calls) != "[second first second]" || fmt.Sprint(o.mounts) != "[second]" {
		t.Fatalf("shutdown lost a failed mount: calls=%v remaining=%v err=%v", calls, o.mounts, err)
	}
	if err := o.closeMounts(func(string, int) error { return nil }, func() {}); err != nil || len(o.mounts) != 0 {
		t.Fatalf("shutdown did not release its remaining mount: mounts=%v err=%v", o.mounts, err)
	}
}

func TestOverlayStateConfinement(t *testing.T) {
	truePath, err := exec.LookPath("true")
	if err != nil {
		t.Fatal(err)
	}
	const repo, sha = "https://example.test/repo.git", "7022ec1fcec6218a14bd33423286b4a937aac141"
	for _, link := range []string{".worktrees", ".worktrees/demo", ".worktrees/demo/upper", ".worktrees/demo/work", ".worktrees/demo/checkout.json", ".worktrees/demo/checkout.json.tmp"} {
		t.Run(link, func(t *testing.T) {
			volume, outside, seeds := t.TempDir(), t.TempDir(), t.TempDir()
			sentinel := filepath.Join(outside, "sentinel")
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(os.WriteFile(sentinel, []byte("unchanged"), 0600))
			path := filepath.Join(volume, link)
			must(os.MkdirAll(filepath.Dir(path), 0755))
			destination := outside
			if filepath.Ext(link) == ".json" || filepath.Ext(link) == ".tmp" {
				destination = sentinel
			}
			must(os.Symlink(destination, path))
			must(os.Mkdir(filepath.Join(seeds, fmt.Sprintf("%x", sha256.Sum256([]byte(repo+"\x00"+sha)))), 0755))
			o := Overlay{UpperRoot: filepath.Join(volume, ".worktrees"), SeedRoot: seeds, Binary: truePath}
			err := o.Checkout(context.Background(), repo, sha, filepath.Join(t.TempDir(), "demo"), CredentialRecord{})
			if (err == nil) != (filepath.Ext(link) == ".tmp") {
				t.Fatalf("unexpected checkout result: %v", err)
			}
			b, err := os.ReadFile(sentinel)
			must(err)
			if string(b) != "unchanged" {
				t.Fatalf("outside state was modified: %q", b)
			}
			entries, err := os.ReadDir(outside)
			must(err)
			if len(entries) != 1 {
				t.Fatalf("unexpected state outside the volume: %v", entries)
			}
		})
	}
}
