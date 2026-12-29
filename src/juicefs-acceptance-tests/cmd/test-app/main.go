package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/cloudfoundry/juicefs-release/src/juicefs-acceptance-tests/internal/testapp"
	"github.com/cloudfoundry/juicefs-release/src/juicefs-acceptance-tests/internal/worktreed"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "credential-helper" {
		if err := worktreed.Credential(os.Args[2], os.Getenv("TEST_GIT_PASSWORD"), os.Getenv("TEST_GIT_URL")); err != nil {
			os.Exit(1)
		}
		return
	}
	directory := os.Getenv("TEST_VOLUME_PATH")
	if directory == "" {
		directory = "/data"
	}
	if len(os.Args) == 2 && os.Args[1] == "git-auth-smoke" {
		commit, err := testapp.GitAuth(context.Background(), directory)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(commit)
		return
	}
	handler, err := testapp.New(directory, os.Getenv("TEST_TOKEN"))
	if err != nil {
		log.Fatal(err)
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	server := &http.Server{Addr: ":" + port, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(server.ListenAndServe())
}
