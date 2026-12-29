package testapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/cloudfoundry/juicefs-release/src/juicefs-acceptance-tests/internal/worktreed"
)

func GitAuth(ctx context.Context, volume string) (string, error) {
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
	r, err := client.Checkout("fixture", "credential-flow", worktreed.Commit)
	if err != nil || r.State != "auth_required" || r.URI == "" {
		return "", fmt.Errorf("MCP checkout did not require authentication (state %q)", r.State)
	}
	skill, err := client.Skill(r.URI)
	if err != nil || skill == "" {
		return "", errors.New("MCP did not provide the Git auth skill")
	}
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + tmp, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + filepath.Join(tmp, "gitconfig")}
	// Git passes the requested operation as the last argument to the helper.
	helper := "!\"$TEST_GIT_HELPER\" credential-helper"
	command = exec.CommandContext(ctx, "git", "config", "--global", "credential.helper", helper)
	command.Env = env
	if err := command.Run(); err != nil {
		return "", errors.New("register Git credential helper failed")
	}
	command = exec.CommandContext(ctx, "bash", "-o", "pipefail", "-c", skill)
	command.Env = append(env, "TEST_GIT_HELPER="+exe, "TEST_GIT_URL="+repo, "TEST_GIT_PASSWORD="+password)
	// Do not forward the pipe's output or Git diagnostics to the app route/logs.
	if err := command.Run(); err != nil {
		return "", errors.New("MCP credential command failed")
	}
	for {
		status, err := client.AuthStatus(r.Attempt)
		if err != nil {
			return "", errors.New("poll MCP checkout failed")
		}
		if status.State == "ready" {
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
