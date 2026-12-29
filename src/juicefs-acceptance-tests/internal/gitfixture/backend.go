// Package gitfixture exposes only the Git smart HTTP read operations needed by
// the acceptance fixture. Authentication is handled by the front-end server.
package gitfixture

import (
	"net/http"
	"net/http/cgi"
	"path/filepath"
)

func Handler(executable, root string) http.Handler {
	backend := &cgi.Handler{
		Path: executable, Root: "/git-fixture", Dir: root,
		Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1",
			"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=http.receivepack", "GIT_CONFIG_VALUE_0=false",
			"GIT_CONFIG_KEY_1=http.getanyfile", "GIT_CONFIG_VALUE_1=false",
			"GIT_EXEC_PATH=" + filepath.Dir(executable)},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/git-fixture/repo.git/info/refs" && r.URL.RawQuery == "service=git-upload-pack":
		case r.Method == http.MethodPost && r.URL.Path == "/git-fixture/repo.git/git-upload-pack" && r.URL.RawQuery == "":
		default:
			http.NotFound(w, r)
			return
		}
		// NGINX has already authenticated the request. Do not pass its credential to Git.
		r = r.Clone(r.Context())
		r.Header.Del("Authorization")
		backend.ServeHTTP(w, r)
	})
}
