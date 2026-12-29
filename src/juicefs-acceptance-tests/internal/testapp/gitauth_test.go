package testapp

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cloudfoundry/juicefs-release/src/juicefs-acceptance-tests/internal/gitfixture"
	"github.com/cloudfoundry/juicefs-release/src/juicefs-acceptance-tests/internal/worktreed"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("the Git credential flow", func() {
	It("reports only pipeline exit codes when credential delivery fails", func(ctx SpecContext) {
		if _, err := exec.LookPath("bash"); err != nil {
			Skip("bash is required for the credential skill")
		}
		command := `printf '%s\n' fake-secret | (cat; printf 'fake-secret\n' >&2; exit 23) | (cat; printf 'Connection refused: fake-secret\n' >&2; exit 42)`
		err := runCredentialSkill(ctx, command, os.Environ())
		Expect(err).To(MatchError("MCP credential command failed (input=0, git credential fill=23, socket client=42; diagnostic=connection refused)"))
	}, SpecTimeout(10*time.Second))

	DescribeTable("runs the MCP skill, Git helper and authenticated smart HTTP checkout", func(ctx SpecContext, socketClient string) {
		for _, bin := range []string{"git", socketClient, "bash"} {
			if _, err := exec.LookPath(bin); err != nil {
				Skip(bin + " is required for the local Git auth integration test")
			}
		}
		if socketClient == "nc" {
			if help, _ := exec.Command("nc", "-h").CombinedOutput(); !strings.Contains(string(help), "-N") || !strings.Contains(string(help), "-U") {
				Skip("OpenBSD netcat is required")
			}
		}
		dir := GinkgoT().TempDir()
		fixture, err := os.ReadFile("../../../../jobs/blobstore/templates/git-fixture.erb")
		Expect(err).NotTo(HaveOccurred())
		var lines []string
		for _, line := range strings.Split(string(fixture), "\n") {
			if !strings.HasPrefix(line, "<%") && !strings.HasPrefix(line, "chown ") {
				lines = append(lines, line)
			}
		}
		script := strings.ReplaceAll(strings.Join(lines, "\n"), "/var/vcap/data/blobstore/git-fixture/repo.git", filepath.Join(dir, "git-fixture/repo.git"))
		cmd := exec.CommandContext(ctx, "bash", "-c", script)
		output, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(output))
		const password = "only-for-local-test"
		authorized, unauthorized := make(chan struct{}, 32), make(chan struct{}, 32)
		gitExecPath, err := exec.CommandContext(ctx, "git", "--exec-path").Output()
		Expect(err).NotTo(HaveOccurred())
		backend := filepath.Join(strings.TrimSpace(string(gitExecPath)), "git-http-backend")
		Expect(backend).To(BeAnExistingFile())
		h := gitfixture.Handler(backend, filepath.Join(dir, "git-fixture"))
		uploads := make(chan struct{}, 32)
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, p, ok := r.BasicAuth()
			if !ok || u != "git-fixture" || p != password {
				unauthorized <- struct{}{}
				w.Header().Set("WWW-Authenticate", `Basic realm="Git fixture"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			authorized <- struct{}{}
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-upload-pack") {
				uploads <- struct{}{}
			}
			h.ServeHTTP(w, r)
		}))
		DeferCleanup(server.Close)
		for _, name := range []string{"test-app", "worktreed"} {
			cmd := exec.CommandContext(ctx, "go", "build", "-mod=vendor", "-o", filepath.Join(dir, name), "./cmd/"+name)
			cmd.Dir = "../.."
			output, err = cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(output))
		}
		app := exec.CommandContext(ctx, filepath.Join(dir, "test-app"), "git-auth-smoke")
		app.Env = append(os.Environ(), "TEST_GIT_URL="+server.URL+"/git-fixture/repo.git", "TEST_GIT_CA="+string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})), "TEST_GIT_PASSWORD="+password, "TEST_VOLUME_PATH="+dir, "TEST_USE_PERL_NETCAT="+strconv.FormatBool(socketClient == "perl"))
		output, err = app.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(output))
		Expect(strings.TrimSpace(string(output))).To(HaveSuffix(worktreed.Commit))
		Expect(string(output)).NotTo(ContainSubstring(password))
		if socketClient == "perl" {
			Expect(string(output)).To(ContainSubstring("using acceptance-only Perl netcat shim"))
		} else {
			Expect(string(output)).NotTo(ContainSubstring("Perl netcat shim"))
		}
		Expect(unauthorized).To(Receive())
		Expect(authorized).To(Receive())
		Expect(uploads).To(Receive())
		for _, suffix := range []string{"/info/refs?service=git-receive-pack", "/HEAD"} {
			r, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/git-fixture/repo.git"+suffix, nil)
			Expect(err).NotTo(HaveOccurred())
			r.SetBasicAuth("git-fixture", password)
			response, err := server.Client().Do(r)
			Expect(err).NotTo(HaveOccurred())
			response.Body.Close()
			Expect(response.StatusCode).To(Equal(http.StatusNotFound))
		}
	}, Entry("with OpenBSD netcat", "nc", SpecTimeout(90*time.Second)), Entry("with Perl on the hosted runner", "perl", SpecTimeout(90*time.Second)))
})
