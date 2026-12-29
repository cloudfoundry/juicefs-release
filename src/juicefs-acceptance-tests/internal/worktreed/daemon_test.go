package worktreed_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudfoundry/juicefs-release/src/juicefs-acceptance-tests/internal/worktreed"
	"github.com/cloudfoundry/juicefs-release/src/juicefs-acceptance-tests/internal/worktreed/fakes"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestDaemon(t *testing.T) { RegisterFailHandler(Fail); RunSpecs(t, "Worktree daemon") }

var _ = Describe("the worktree MCP daemon", func() {
	const repo = "https://example.test/project/repo.git"
	const commit = "7022ec1fcec6218a14bd33423286b4a937aac141"
	var socket, root string
	var backend *fakes.FakeCheckout
	var ttl time.Duration
	BeforeEach(func() {
		ttl = 5 * time.Minute
	})

	It("echoes string and zero request IDs without responding to notifications", func(ctx SpecContext) {
		conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(conn.Close)
		deadline, _ := ctx.Deadline()
		Expect(conn.SetDeadline(deadline)).To(Succeed())
		dec := json.NewDecoder(conn)
		for i, id := range []string{`"startup"`, `0`} {
			method := "initialize"
			if i == 1 {
				_, err = io.WriteString(conn, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
				Expect(err).NotTo(HaveOccurred())
				method = "tools/list"
			}
			_, err = io.WriteString(conn, `{"jsonrpc":"2.0","id":`+id+`,"method":"`+method+`"}`+"\n")
			Expect(err).NotTo(HaveOccurred())
			var reply struct{ ID, Result json.RawMessage }
			Expect(dec.Decode(&reply)).To(Succeed())
			Expect(string(reply.ID)).To(Equal(id))
			Expect(reply.Result).NotTo(BeEmpty())
		}
	}, SpecTimeout(10*time.Second))

	It("allows polling past the previous cumulative request and response budgets", func(ctx SpecContext) {
		client, err := worktreed.Dial(ctx, socket)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(client.Close)
		pending, err := client.Checkout("fixture", "demo", commit)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending.State).To(Equal("auth_required"))
		for i := 0; i < 1200; i++ {
			out, err := client.AuthStatus(pending.Attempt)
			Expect(err).NotTo(HaveOccurred())
			Expect(out.State).To(Equal("auth_required"))
		}
	}, SpecTimeout(10*time.Second))

	It("rejects an oversized individual request", func(ctx SpecContext) {
		conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(conn.Close)
		deadline, _ := ctx.Deadline()
		Expect(conn.SetDeadline(deadline)).To(Succeed())
		_, _ = io.WriteString(conn, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"padding":"`+strings.Repeat("x", 64<<10)+`"}}`+"\n")
		_, err = conn.Read(make([]byte, 1))
		Expect(err).To(HaveOccurred())
		if timeout, ok := err.(net.Error); ok {
			Expect(timeout.Timeout()).To(BeFalse())
		}
	}, SpecTimeout(10*time.Second))
	JustBeforeEach(func() {
		dir := GinkgoT().TempDir()
		socket, root = filepath.Join(dir, "mcp.sock"), filepath.Join(dir, "worktrees")
		backend = &fakes.FakeCheckout{}
		backend.CheckoutReturnsOnCall(0, worktreed.ErrAuthentication)
		backend.CheckoutReturnsOnCall(1, nil)
		l, err := worktreed.Listen(socket)
		Expect(err).NotTo(HaveOccurred())
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- worktreed.Serve(ctx, l, worktreed.Config{Repositories: map[string]string{"fixture": repo}, Root: root, InboxTimeout: ttl}, backend)
		}()
		DeferCleanup(func() { cancel(); Eventually(done).Should(Receive(Succeed())) })
	})

	It("uses one credential record for the exact repo and completes the requested checkout", func(ctx SpecContext) {
		client, err := worktreed.Dial(ctx, socket)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(client.Close)
		result, err := client.Checkout("fixture", "demo", commit)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal("auth_required"))
		command, err := client.Skill(result.URI)
		Expect(err).NotTo(HaveOccurred())
		Expect(command).To(ContainSubstring("git -c credential.useHttpPath=true credential fill"))
		Expect(backend.CheckoutCallCount()).To(Equal(1))
		_, err = client.Checkout("fixture", "demo", "0000000000000000000000000000000000000000")
		Expect(err).To(HaveOccurred())
		Expect(worktreed.Submit(ctx, result.Socket, "protocol=https\nhost=example.test\npath=project/repo.git\nusername=alice\npassword=fake-secret\n\n")).To(Succeed())
		Eventually(func() string {
			out, err := client.AuthStatus(result.Attempt)
			Expect(err).NotTo(HaveOccurred())
			return out.State
		}).Should(Equal("ready"))
		Expect(backend.CheckoutCallCount()).To(Equal(2))
		_, url, sha, path, credential := backend.CheckoutArgsForCall(1)
		Expect(url).To(Equal(repo))
		Expect(sha).To(Equal(commit))
		Expect(path).To(Equal(filepath.Join(root, "demo")))
		Expect(credential.Username).To(Equal("alice"))
		Expect(credential.Password).To(Equal("fake-secret"))
		_, err = os.Stat(result.Socket)
		Expect(os.IsNotExist(err)).To(BeTrue())
	}, SpecTimeout(10*time.Second))

	It("rejects repos outside the allowlist before making a checkout attempt", func(ctx SpecContext) {
		client, err := worktreed.Dial(ctx, socket)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(client.Close)
		_, err = client.Checkout("unlisted", "demo", commit)
		Expect(err).To(HaveOccurred())
		Expect(backend.CheckoutCallCount()).To(BeZero())
	}, SpecTimeout(10*time.Second))

	It("checks out a public repository without opening a credential inbox", func(ctx SpecContext) {
		backend.CheckoutReturnsOnCall(0, nil)
		client, err := worktreed.Dial(ctx, socket)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(client.Close)
		out, err := client.Checkout("fixture", "public", commit)
		Expect(err).NotTo(HaveOccurred())
		Expect(out.State).To(Equal("ready"))
		Expect(out.Commit).To(Equal(commit))
		Expect(out.Path).To(Equal(filepath.Join(root, "public")))
		Expect(out.Socket).To(BeEmpty())
		Expect(backend.CheckoutCallCount()).To(Equal(1))
		again, err := client.Checkout("fixture", "another", commit)
		Expect(err).NotTo(HaveOccurred())
		Expect(again.State).To(Equal("ready"))
		Expect(backend.CheckoutCallCount()).To(Equal(2))
	}, SpecTimeout(10*time.Second))
	It("serves other clients while a checkout is running without starting a second checkout", func(ctx SpecContext) {
		entered, release := make(chan struct{}), make(chan struct{})
		backend.CheckoutCalls(func(ctx context.Context, _, _, path string, _ worktreed.CredentialRecord) error {
			if filepath.Base(path) == "first" {
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		})
		first, err := worktreed.Dial(ctx, socket)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(first.Close)
		firstDone := make(chan error, 1)
		go func() { _, err := first.Checkout("fixture", "first", commit); firstDone <- err }()
		Eventually(entered).Should(BeClosed())
		second, err := worktreed.Dial(ctx, socket)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(second.Close)
		secondDone := make(chan error, 1)
		go func() { _, err := second.Checkout("fixture", "second", commit); secondDone <- err }()
		Consistently(backend.CheckoutCallCount).Should(Equal(1))
		close(release)
		Eventually(firstDone).Should(Receive(Succeed()))
		Eventually(secondDone).Should(Receive(Succeed()))
		Expect(backend.CheckoutCallCount()).To(Equal(2))
	}, SpecTimeout(10*time.Second))

	It("consumes the inbox but never forwards credentials for a different path", func(ctx SpecContext) {
		client, err := worktreed.Dial(ctx, socket)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(client.Close)
		pending, err := client.Checkout("fixture", "demo", commit)
		Expect(err).NotTo(HaveOccurred())
		Expect(worktreed.Submit(ctx, pending.Socket, "protocol=https\nhost=example.test\npath=another/repo.git\nusername=alice\npassword=fake-secret\n")).To(Succeed())
		Eventually(func() string {
			out, err := client.AuthStatus(pending.Attempt)
			Expect(err).NotTo(HaveOccurred())
			return out.State
		}).Should(Equal("failed"))
		Expect(backend.CheckoutCallCount()).To(Equal(1))
		Expect(worktreed.Submit(ctx, pending.Socket, "ignored\n")).NotTo(Succeed())
	}, SpecTimeout(10*time.Second))

	Context("when the one-shot inbox expires", func() {
		BeforeEach(func() { ttl = 100 * time.Millisecond })
		It("unlinks the socket without attempting an authenticated fetch", func(ctx SpecContext) {
			client, err := worktreed.Dial(ctx, socket)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(client.Close)
			pending, err := client.Checkout("fixture", "demo", commit)
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() string {
				out, err := client.AuthStatus(pending.Attempt)
				Expect(err).NotTo(HaveOccurred())
				return out.State
			}).Should(Equal("expired"))
			_, err = os.Stat(pending.Socket)
			Expect(os.IsNotExist(err)).To(BeTrue())
			Expect(backend.CheckoutCallCount()).To(Equal(1))
		}, SpecTimeout(10*time.Second))
	})
})
