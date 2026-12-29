package testapp

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/cloudfoundry/juicefs-release/src/juicefs-acceptance-tests/internal/worktreed"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("the Git credential flow", func() {
	It("runs the actual MCP skill, helper and Git checkout against a TLS-protected dumb HTTP repository", func(ctx SpecContext) {
		for _, bin := range []string{"git", "nc", "bash"} {
			if _, err := exec.LookPath(bin); err != nil {
				Skip(bin + " is required for the local Git auth integration test")
			}
		}
		if help, _ := exec.Command("nc", "-h").CombinedOutput(); !strings.Contains(string(help), "-N") || !strings.Contains(string(help), "-U") {
			Skip("OpenBSD netcat is required")
		}
		dir := GinkgoT().TempDir()
		fixture, err := os.ReadFile("../../../../jobs/blobstore/templates/git-fixture.erb")
		Expect(err).NotTo(HaveOccurred())
		var lines []string
		for _, line := range strings.Split(string(fixture), "\n") {
			if !strings.HasPrefix(line, "<%") {
				lines = append(lines, line)
			}
		}
		script := strings.ReplaceAll(strings.Join(lines, "\n"), "/var/vcap/data/blobstore/git-fixture/repo.git", filepath.Join(dir, "git-fixture/repo.git"))
		cmd := exec.CommandContext(ctx, "bash", "-c", script)
		output, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(output))
		const password = "only-for-local-test"
		authorized, unauthorized := make(chan struct{}, 32), make(chan struct{}, 32)
		h := http.FileServer(http.Dir(dir))
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, p, ok := r.BasicAuth()
			if !ok || u != "git-fixture" || p != password {
				unauthorized <- struct{}{}
				w.Header().Set("WWW-Authenticate", `Basic realm="Git fixture"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			authorized <- struct{}{}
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
		app.Env = append(os.Environ(), "TEST_GIT_URL="+server.URL+"/git-fixture/repo.git", "TEST_GIT_CA="+string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})), "TEST_GIT_PASSWORD="+password, "TEST_VOLUME_PATH="+dir)
		output, err = app.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(output))
		Expect(strings.TrimSpace(string(output))).To(Equal(worktreed.Commit))
		Expect(unauthorized).To(Receive())
		Expect(authorized).To(Receive())
	}, SpecTimeout(90*time.Second))
})
