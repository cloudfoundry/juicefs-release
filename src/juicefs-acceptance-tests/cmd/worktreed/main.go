package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/cloudfoundry/juicefs-release/src/juicefs-acceptance-tests/internal/worktreed"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: worktreed CONFIG.json")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := worktreed.Run(ctx, os.Args[1]); err != nil {
		log.Fatal(err)
	}
}
