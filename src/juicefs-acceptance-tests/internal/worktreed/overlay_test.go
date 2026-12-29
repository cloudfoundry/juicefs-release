package worktreed

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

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
