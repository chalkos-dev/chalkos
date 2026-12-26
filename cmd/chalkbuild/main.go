// Command chalkbuild prepares the images Nix builds for a chalkos cluster's nodes.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/chalkos-dev/chalkos/pkg/chalkbuild"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// The first signal ends the context; the next one kills the process.
	context.AfterFunc(ctx, stop)
	status := chalkbuild.Execute(ctx, chalkbuild.NewCommand())
	stop()
	os.Exit(status)
}
