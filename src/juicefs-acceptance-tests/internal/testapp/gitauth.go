package testapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/cloudfoundry/juicefs-release/src/juicefs-acceptance-tests/internal/worktreed"
)

func GitAuth(ctx context.Context, volume string) (_ string, err error) {
	started := time.Now()
	stage := "configure fixture"
	defer func() {
		// Report the stage even when an underlying error is not safe to log.
		log.Printf("git-auth: finished stage=%q success=%t elapsed=%s", stage, err == nil, time.Since(started).Round(time.Millisecond))
	}()
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	repo, password, ca := os.Getenv("TEST_GIT_URL"), os.Getenv("TEST_GIT_PASSWORD"), os.Getenv("TEST_GIT_CA")
	if repo == "" || password == "" || ca == "" {
		return "", errors.New("Git auth fixture not configured")
	}
	tmp, err := os.MkdirTemp("", "git-auth-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	caFile := filepath.Join(tmp, "ca.pem")
	if err := os.WriteFile(caFile, []byte(ca), 0600); err != nil {
		return "", err
	}
	root, err := os.MkdirTemp(volume, "worktree-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(root)
	cfg := worktreed.Config{Root: root, Socket: filepath.Join(tmp, "mcp.sock"), CAFile: caFile, Repositories: map[string]string{"fixture": repo}}
	external := os.Getenv("TEST_WORKTREED_SOCKET")
	if external != "" {
		cfg.Socket = external
		cfg.Root = filepath.Join(filepath.Dir(external), "trees")
	}
	log.Printf("git-auth: starting deployed_daemon=%t uid=%d gid=%d", external != "", os.Geteuid(), os.Getegid())
	config := filepath.Join(tmp, "config.json")
	data, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(config, data, 0600); err != nil {
		return "", err
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	command := exec.CommandContext(ctx, filepath.Join(filepath.Dir(exe), "worktreed"), config)
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + tmp}
	if external == "" {
		if err := command.Start(); err != nil {
			return "", fmt.Errorf("start worktree daemon: %w", err)
		}
		defer func() { _ = command.Process.Kill(); _ = command.Wait() }()
	}
	var client *worktreed.Client
	stage = "connect to MCP socket"
	for i := 0; i < 100; i++ {
		client, err = worktreed.Dial(ctx, cfg.Socket)
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	if err != nil {
		return "", errors.New("connect to MCP daemon failed")
	}
	defer client.Close()
	log.Printf("git-auth: connected to MCP after %s", time.Since(started).Round(time.Millisecond))
	stage = "request checkout"
	r, err := client.Checkout("fixture", "credential-flow", worktreed.Commit)
	if err != nil || r.State != "auth_required" || r.URI == "" {
		return "", fmt.Errorf("MCP checkout did not require authentication (state %q)", r.State)
	}
	log.Print("git-auth: checkout requires credentials")
	stage = "read auth skill"
	skill, err := client.Skill(r.URI)
	if err != nil || skill == "" {
		return "", errors.New("MCP did not provide the Git auth skill")
	}
	path := os.Getenv("PATH")
	if os.Getenv("TEST_USE_PERL_NETCAT") == "true" {
		if err := os.WriteFile(filepath.Join(tmp, "nc"), []byte(perlNetcat), 0700); err != nil {
			return "", fmt.Errorf("install acceptance netcat shim: %w", err)
		}
		path = tmp + string(os.PathListSeparator) + path
		log.Print("git-auth: using acceptance-only Perl netcat shim")
	}
	env := []string{"PATH=" + path, "HOME=" + tmp, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + filepath.Join(tmp, "gitconfig")}
	// Git passes the requested operation as the last argument to the helper.
	helper := "!\"$TEST_GIT_HELPER\" credential-helper"
	command = exec.CommandContext(ctx, "git", "config", "--global", "credential.helper", helper)
	stage = "register credential helper"
	command.Env = env
	if err := command.Run(); err != nil {
		return "", errors.New("register Git credential helper failed")
	}
	stage = "inspect credential inbox"
	info, err := os.Lstat(r.Socket)
	if err != nil {
		return "", fmt.Errorf("inspect MCP credential inbox: %w", err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return "", fmt.Errorf("MCP credential inbox is not a Unix socket (mode=%s)", info.Mode())
	}
	log.Printf("git-auth: inbox visible path_bytes=%d mode=%s", len(r.Socket), info.Mode())
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		log.Printf("git-auth: inbox owner uid=%d gid=%d", stat.Uid, stat.Gid)
	}
	if parent, err := os.Stat(filepath.Dir(r.Socket)); err == nil {
		if stat, ok := parent.Sys().(*syscall.Stat_t); ok {
			log.Printf("git-auth: inbox directory mode=%s uid=%d gid=%d", parent.Mode(), stat.Uid, stat.Gid)
		}
	}
	stage = "execute credential skill"
	if err := runCredentialSkill(ctx, skill, append(env, "TEST_GIT_HELPER="+exe, "TEST_GIT_URL="+repo, "TEST_GIT_PASSWORD="+password)); err != nil {
		log.Printf("git-auth: %v", err)
		return "", err
	}
	log.Print("git-auth: credential pipeline exited successfully")
	stage = "poll checkout"
	for {
		status, err := client.AuthStatus(r.Attempt)
		if err != nil {
			return "", errors.New("poll MCP checkout failed")
		}
		if status.State == "ready" {
			log.Printf("git-auth: checkout ready after %s", time.Since(started).Round(time.Millisecond))
			stage = "verify and write mounted worktree"
			if status.Path != filepath.Join(cfg.Root, "credential-flow") {
				return "", errors.New("MCP returned an unexpected worktree path")
			}
			proof, err := os.ReadFile(filepath.Join(status.Path, "proof.txt"))
			if err != nil || string(proof) != worktreed.Proof || status.Commit != worktreed.Commit {
				return "", errors.New("worktree checkout did not match the fixture")
			}
			if _, err := os.Stat(r.Socket); !os.IsNotExist(err) {
				return "", errors.New("credential inbox was not removed")
			}
			if external != "" {
				f, err := os.OpenFile(filepath.Join(status.Path, "acceptance-edit.txt"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
				if err != nil {
					return "", fmt.Errorf("write through mounted worktree: %w", err)
				}
				_, writeErr := f.WriteString(worktreed.Proof)
				if writeErr == nil {
					writeErr = f.Sync()
				}
				closeErr := f.Close()
				if err := errors.Join(writeErr, closeErr); err != nil {
					return "", err
				}
			}
			return status.Commit, nil
		}
		if status.State != "auth_required" {
			return "", fmt.Errorf("MCP checkout ended in state %q", status.State)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

var credentialStages = regexp.MustCompile(`^([0-9]{1,3}) ([0-9]{1,3}) ([0-9]{1,3})\n$`)

// perlNetcat implements only the invocation returned by worktreed. It is
// installed in the test app's private PATH, never on the cell or stack image.
const perlNetcat = `#!/usr/bin/env perl
use strict;
use warnings;
use IO::Socket::UNIX;
@ARGV == 3 && $ARGV[0] eq '-N' && $ARGV[1] eq '-U' or die "expected nc -N -U SOCKET\n";
my $socket = IO::Socket::UNIX->new(Peer => $ARGV[2]) or die "connect to credential socket: $!\n";
while (1) {
    my $count = read(STDIN, my $buffer, 4096);
    defined $count or die "read credential pipe: $!\n";
    last unless $count;
    print {$socket} $buffer or die "write credential socket: $!\n";
}
close($socket) or die "close credential socket: $!\n";
`

func runCredentialSkill(ctx context.Context, skill string, env []string) error {
	// Keep the daemon-supplied pipeline intact. Discard its output; classify
	// stderr locally, and never forward raw subprocess diagnostics.
	script := "{\n" + skill + `
stages=("${PIPESTATUS[@]}")
} >/dev/null
if ((${#stages[@]} != 3)); then exit 1; fi
printf '%s %s %s\n' "${stages[@]}"
(( stages[0] == 0 && stages[1] == 0 && stages[2] == 0 ))`
	cmd := exec.CommandContext(ctx, "bash", "-o", "pipefail", "-c", script)
	cmd.Env = env
	var stderr boundedDiagnostic
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("MCP credential command: %w", ctx.Err())
	}
	if match := credentialStages.FindSubmatch(output); match != nil {
		return fmt.Errorf("MCP credential command failed (input=%s, git credential fill=%s, socket client=%s; diagnostic=%s)", match[1], match[2], match[3], stderr.category())
	}
	return fmt.Errorf("MCP credential command failed without pipeline status (diagnostic=%s)", stderr.category())
}

type boundedDiagnostic struct{ bytes.Buffer }

func (d *boundedDiagnostic) Write(p []byte) (int, error) {
	if n := min(len(p), 4096-d.Len()); n > 0 {
		_, _ = d.Buffer.Write(p[:n])
	}
	return len(p), nil
}

func (d *boundedDiagnostic) category() string {
	text := strings.ToLower(d.String())
	for _, entry := range []struct{ match, category string }{
		{"could not read username", "Git could not obtain a username"},
		{"could not read password", "Git could not obtain a password"},
		{"command not found", "pipeline executable not found"},
		{"invalid option", "unsupported command option"},
		{"permission denied", "permission denied"},
		{"connection refused", "connection refused"},
		{"no such file or directory", "file or socket not found"},
		{"broken pipe", "broken pipe"},
		{"connection reset", "connection reset"},
	} {
		if strings.Contains(text, entry.match) {
			return entry.category
		}
	}
	if text == "" {
		return "no stderr"
	}
	return "unclassified stderr (withheld)"
}

func resumeGitWorktree(ctx context.Context) (string, error) {
	socket := os.Getenv("TEST_WORKTREED_SOCKET")
	if socket == "" {
		return "", errors.New("worktree socket not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	client, err := worktreed.Dial(ctx, socket)
	if err != nil {
		return "", err
	}
	defer client.Close()
	result, err := client.Checkout("fixture", "credential-flow", worktreed.Commit)
	if err != nil || result.State != "ready" || result.Commit != worktreed.Commit || result.Path != filepath.Join(filepath.Dir(socket), "trees", "credential-flow") {
		return "", fmt.Errorf("worktree did not resume (state %q)", result.State)
	}
	b, err := os.ReadFile(filepath.Join(result.Path, "acceptance-edit.txt"))
	if err != nil {
		return "", err
	}
	return string(b), nil
}
