package main

import (
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/cloudfoundry/juicefs-release/src/juicefs-acceptance-tests/internal/gitfixture"
)

func main() {
	if len(os.Args) != 4 {
		log.Fatal("usage: git-fixture SOCKET GIT REPOSITORY_ROOT")
	}
	socket := os.Args[1]
	if info, err := os.Lstat(socket); err == nil && info.Mode()&os.ModeSocket != 0 {
		if err := os.Remove(socket); err != nil {
			log.Fatal(err)
		}
	}
	l, err := net.Listen("unix", socket)
	if err != nil {
		log.Fatal(err)
	}
	defer l.Close()
	if err := os.Chmod(socket, 0600); err != nil {
		log.Fatal(err)
	}
	s := &http.Server{Handler: gitfixture.Handler(os.Args[2], os.Args[3]), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second}
	log.Fatal(s.Serve(l))
}
