// Package worktreed serves named Git checkouts over a binding-local MCP socket.
package worktreed

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	Commit = "7022ec1fcec6218a14bd33423286b4a937aac141"
	Proof  = "JuiceFS WebDAV credential fixture\n"
	user   = "git-fixture"
)

type message struct {
	Version string          `json:"jsonrpc"`
	ID      int             `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type Reply struct {
	State   string `json:"state"`
	Command string `json:"command,omitempty"`
	Commit  string `json:"commit,omitempty"`
	URI     string `json:"uri,omitempty"`
	Attempt string `json:"attempt,omitempty"`
	Socket  string `json:"socket,omitempty"`
	Path    string `json:"path,omitempty"`
}

func raw(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

func gitEnv() []string {
	env := os.Environ()
	for i := 0; i < len(env); {
		key, _, _ := strings.Cut(env[i], "=")
		if (strings.HasPrefix(key, "GIT_") && key != "GIT_EXEC_PATH") || strings.HasPrefix(key, "TEST_") || strings.HasPrefix(key, "WORKTREED_ASKPASS_") {
			env = append(env[:i], env[i+1:]...)
		} else {
			i++
		}
	}
	return append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
}

type Config struct {
	Repositories map[string]string `json:"repositories"`
	Root         string            `json:"root"`
	Socket       string            `json:"socket"`
	CAFile       string            `json:"caFile"`
	ClientRoot   string            `json:"clientRoot"`
	SocketUID    *int              `json:"socketUID"`
	UpperRoot    string            `json:"upperRoot"`
	SeedRoot     string            `json:"seedRoot"`
	OverlayBin   string            `json:"overlayBin"`
	InboxTimeout time.Duration     `json:"-"`
}

type CredentialRecord struct{ Username, Password string }

//counterfeiter:generate -o fakes/checkout.go . Checkout
type Checkout interface {
	Checkout(context.Context, string, string, string, CredentialRecord) error
}

var ErrAuthentication = errors.New("repository requires authentication")
var revision = regexp.MustCompile(`^[0-9a-f]{40}$`)
var workspaceName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,40}$`)

func Listen(socket string) (*net.UnixListener, error) {
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socket, 0600); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// Serve serializes checkouts for a singleton workspace binding.
func Serve(ctx context.Context, l *net.UnixListener, cfg Config, backend Checkout) error {
	defer l.Close()
	stop := context.AfterFunc(ctx, func() { _ = l.Close() })
	defer stop()
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		_ = session(ctx, c, cfg, backend)
	}
}

func session(ctx context.Context, c *net.UnixConn, cfg Config, backend Checkout) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	_ = c.SetDeadline(time.Now().Add(7 * time.Minute))
	enc, dec := json.NewEncoder(c), json.NewDecoder(io.LimitReader(c, 64<<10))
	state, commit := "idle", ""
	var inbox *net.UnixListener
	var result <-chan error
	var attempt, repo, sha, worktree string
	var inboxDir string
	clientPath := func(path string) string {
		if cfg.ClientRoot == "" {
			return path
		}
		rel, err := filepath.Rel(filepath.Dir(cfg.Socket), path)
		if err != nil {
			return path
		}
		return filepath.Join(cfg.ClientRoot, rel)
	}
	defer func() {
		cancel()
		if inbox != nil {
			_ = inbox.Close()
		}
		if result != nil {
			<-result
		}
		if inboxDir != "" {
			_ = os.Remove(inboxDir)
		}
	}()
	for {
		var m message
		if err := dec.Decode(&m); err != nil {
			return err
		}
		if m.ID == 0 {
			continue
		}
		out := message{Version: "2.0", ID: m.ID}
		switch m.Method {
		case "initialize":
			out.Result = raw(map[string]any{"protocolVersion": "2024-11-05", "serverInfo": map[string]string{"name": "worktreed", "version": "1"}, "capabilities": map[string]any{"tools": struct{}{}, "resources": struct{}{}}})
		case "tools/list":
			out.Result = raw(map[string]any{"tools": []any{
				map[string]any{"name": "list_repositories", "description": "List allowed repository aliases", "inputSchema": schema()},
				map[string]any{"name": "checkout", "description": "Check out a pinned revision of an allowed repository", "inputSchema": schema("repository", "name", "revision")},
				map[string]any{"name": "auth_status", "description": "Poll credential delivery and checkout", "inputSchema": schema("attempt")},
			}})
		case "resources/list":
			resources := []map[string]string{}
			if state == "auth_required" {
				resources = append(resources, map[string]string{"uri": "skill://worktree/git-auth/" + attempt, "name": "Git credential submission", "mimeType": "application/json"})
			}
			out.Result = raw(map[string]any{"resources": resources})
		case "resources/read":
			var p struct{ URI string }
			if json.Unmarshal(m.Params, &p) != nil || p.URI != "skill://worktree/git-auth/"+attempt || inbox == nil || state != "auth_required" {
				out.Error = &rpcError{-32602, "no active auth skill"}
				break
			}
			command := "printf '%s\\n\\n' " + shellQuote("url="+repo) + " | git -c credential.useHttpPath=true credential fill | nc -N -U " + shellQuote(clientPath(inbox.Addr().String()))
			out.Result = raw(map[string]any{"contents": []map[string]string{{"uri": p.URI, "mimeType": "application/json", "text": string(raw(Reply{Command: command}))}}})
		case "tools/call":
			var p struct {
				Name      string
				Arguments struct{ Repository, Name, Revision, Attempt string }
			}
			if json.Unmarshal(m.Params, &p) != nil {
				out.Error = &rpcError{-32602, "invalid arguments"}
				break
			}
			switch p.Name {
			case "list_repositories":
				out.Result = raw(map[string]any{"content": []content{{"text", string(raw(cfg.Repositories))}}})
			case "checkout":
				if state != "idle" {
					out.Error = &rpcError{-32602, "checkout already started"}
					break
				}
				repo = cfg.Repositories[p.Arguments.Repository]
				sha = p.Arguments.Revision
				u, err := url.Parse(repo)
				if state != "idle" || err != nil || u.Scheme != "https" || u.User != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || !workspaceName.MatchString(p.Arguments.Name) || !revision.MatchString(sha) {
					out.Error = &rpcError{-32602, "invalid checkout"}
					break
				}
				path := filepath.Join(cfg.Root, p.Arguments.Name)
				worktree = path
				err = backend.Checkout(ctx, repo, sha, path, CredentialRecord{})
				if err == nil {
					state, commit = "ready", sha
					break
				}
				if !errors.Is(err, ErrAuthentication) {
					state = "failed"
					break
				}
				inboxDir, err = os.MkdirTemp(filepath.Dir(c.LocalAddr().String()), "a-")
				if err != nil {
					return err
				}
				attempt = filepath.Base(inboxDir)
				inbox, err = Listen(filepath.Join(inboxDir, "in"))
				if err != nil {
					return err
				}
				if cfg.SocketUID != nil {
					if err := os.Chown(inboxDir, *cfg.SocketUID, -1); err != nil {
						return err
					}
					if err := os.Chown(inbox.Addr().String(), *cfg.SocketUID, -1); err != nil {
						return err
					}
				}
				ttl := cfg.InboxTimeout
				if ttl <= 0 {
					ttl = 5 * time.Minute
				}
				_ = inbox.SetDeadline(time.Now().Add(ttl))
				done := make(chan error, 1)
				result = done
				go func(inbox *net.UnixListener, inboxDir, repo, sha string) {
					cred, err := receive(ctx, inbox, u)
					_ = os.Remove(inboxDir)
					if err == nil {
						err = backend.Checkout(ctx, repo, sha, path, cred)
					}
					done <- err
				}(inbox, inboxDir, repo, sha)
				state = "auth_required"
			case "auth_status":
				if attempt == "" || p.Arguments.Attempt != attempt {
					out.Error = &rpcError{-32602, "unknown attempt"}
					break
				}
				select {
				case err := <-result:
					state, result = "failed", nil
					if err == nil {
						state, commit = "ready", sha
					} else if errors.Is(err, os.ErrDeadlineExceeded) {
						state = "expired"
					}
				default:
				}
			default:
				out.Error = &rpcError{-32602, "unknown tool"}
			}
			if out.Error == nil && out.Result == nil {
				v := Reply{State: state, Commit: commit, Attempt: attempt}
				if state == "ready" {
					v.Path = clientPath(worktree)
				}
				if state == "auth_required" {
					v.Socket = clientPath(inbox.Addr().String())
					v.URI = "skill://worktree/git-auth/" + attempt
				}
				out.Result = raw(map[string]any{"content": []content{{"text", string(raw(v))}}})
			}
		default:
			out.Error = &rpcError{-32601, "unknown method"}
		}
		if err := enc.Encode(out); err != nil || state == "ready" || state == "failed" || state == "expired" {
			return err
		}
	}
}

func schema(keys ...string) map[string]any {
	properties := map[string]any{}
	for _, k := range keys {
		properties[k] = map[string]string{"type": "string"}
	}
	s := map[string]any{"type": "object", "properties": properties}
	if len(keys) > 0 {
		s["required"] = keys
	}
	return s
}

// Run starts the daemon from a JSON config. Its caller owns the socket directory.
func Run(ctx context.Context, path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var cfg Config
	if json.Unmarshal(b, &cfg) != nil || !filepath.IsAbs(cfg.Root) || !filepath.IsAbs(cfg.Socket) || len(cfg.Repositories) == 0 {
		return errors.New("invalid worktree daemon config")
	}
	l, err := Listen(cfg.Socket)
	if err != nil {
		return err
	}
	defer l.Close()
	if cfg.SocketUID != nil {
		if err := os.Chown(cfg.Socket, *cfg.SocketUID, -1); err != nil {
			return err
		}
	}
	var backend Checkout = Git{CAFile: cfg.CAFile}
	if cfg.OverlayBin != "" {
		if !filepath.IsAbs(cfg.SeedRoot) || !filepath.IsAbs(cfg.UpperRoot) || !filepath.IsAbs(cfg.OverlayBin) {
			return errors.New("invalid overlay config")
		}
		o := &Overlay{Git: Git{CAFile: cfg.CAFile}, SeedRoot: cfg.SeedRoot, UpperRoot: cfg.UpperRoot, Binary: cfg.OverlayBin, UID: cfg.SocketUID}
		defer o.Close()
		backend = o
	}
	return Serve(ctx, l, cfg, backend)
}

// Askpass supplies Git's child process with the credential for the active clone.
func Askpass(prompt string) bool {
	key := "WORKTREED_ASKPASS_PASSWORD"
	if strings.HasPrefix(prompt, "Username") {
		key = "WORKTREED_ASKPASS_USER"
	}
	value := os.Getenv(key)
	if value == "" {
		return false
	}
	fmt.Println(value)
	return true
}

func receive(ctx context.Context, inbox *net.UnixListener, repo *url.URL) (CredentialRecord, error) {
	c, err := inbox.AcceptUnix()
	_ = inbox.Close() // Unlink after the first connection, including invalid submissions.
	if err != nil {
		return CredentialRecord{}, err
	}
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	// Git credential fill terminates its output with EOF, not a blank line.
	fields, err := readRecord(io.LimitReader(c, (16<<10)+1))
	_ = c.Close()
	if err != nil || fields["protocol"] != "https" || fields["host"] != repo.Host || fields["path"] != strings.TrimPrefix(repo.Path, "/") || fields["username"] == "" || fields["password"] == "" {
		return CredentialRecord{}, errors.New("credential did not match repository")
	}
	return CredentialRecord{fields["username"], fields["password"]}, nil
}

type Git struct{ CAFile string }

func (g Git) Checkout(ctx context.Context, repo, sha, worktree string, credential CredentialRecord) error {
	if err := os.MkdirAll(filepath.Dir(worktree), 0700); err != nil {
		return err
	}
	if _, err := os.Lstat(worktree); !errors.Is(err, os.ErrNotExist) {
		return errors.New("worktree already exists")
	}
	tmp, err := os.MkdirTemp(filepath.Dir(worktree), ".checkout-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	args := []string{"-c", "credential.helper=", "-c", "http.followRedirects=false"}
	if g.CAFile != "" {
		args = append(args, "-c", "http.sslCAInfo="+g.CAFile)
	}
	cmd := exec.CommandContext(ctx, "git", append(args, "clone", "--no-checkout", "--", repo, tmp)...)
	cmd.Env = append(gitEnv(), "LC_ALL=C", "GIT_ASKPASS="+exe, "WORKTREED_ASKPASS_PASSWORD="+credential.Password, "WORKTREED_ASKPASS_USER="+credential.Username)
	if out, err := cmd.CombinedOutput(); err != nil {
		if credential.Username == "" && (strings.Contains(string(out), "could not read Username") || strings.Contains(string(out), "Authentication failed")) {
			return ErrAuthentication
		}
		return errors.New("Git clone failed")
	}
	cmd = exec.CommandContext(ctx, "git", "-C", tmp, "checkout", "--detach", sha)
	cmd.Env = gitEnv()
	if cmd.Run() != nil {
		return errors.New("Git checkout failed")
	}
	return os.Rename(tmp, worktree)
}

func readRecord(r io.Reader) (map[string]string, error) {
	b, err := io.ReadAll(r)
	if err != nil || len(b) > 16<<10 || !strings.HasSuffix(string(b), "\n") {
		return nil, errors.New("incomplete credential record")
	}
	fields := map[string]string{}
	s := bufio.NewScanner(strings.NewReader(string(b)))
	for s.Scan() {
		if s.Text() == "" {
			return fields, nil
		}
		key, value, ok := strings.Cut(s.Text(), "=")
		if !ok || key == "" {
			return nil, errors.New("invalid credential record")
		}
		if _, exists := fields[key]; exists {
			return nil, errors.New("duplicate credential field")
		}
		fields[key] = value
	}
	return fields, s.Err()
}

// Credential is the test app's Git helper. Only Git captures its stdout.
func Credential(operation, password, expectedURL string) error {
	if operation != "get" {
		return nil
	}
	u, err := url.Parse(expectedURL)
	if err != nil {
		return errors.New("invalid helper URL")
	}
	fields, err := readRecord(io.LimitReader(os.Stdin, (16<<10)+1))
	if err != nil || fields["protocol"] != "https" || fields["host"] != u.Host || fields["path"] != strings.TrimPrefix(u.Path, "/") || password == "" || strings.ContainsAny(password, "\r\n\x00") {
		return errors.New("credential helper request did not match fixture")
	}
	_, err = fmt.Fprintf(os.Stdout, "username=%s\npassword=%s\n\n", user, password)
	return err
}
