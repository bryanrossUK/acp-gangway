// Command acp-gangway puts a stdio ACP agent on the network over WebSocket,
// with built-in TLS, pairing and a revocable token per pairing.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/bryanrossuk/acp-gangway/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(cli.Run(ctx, os.Args[1:], cli.IO{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}))
}
