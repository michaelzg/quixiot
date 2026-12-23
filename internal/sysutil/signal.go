package sysutil

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// SignalContext returns a context that ends on the first SIGINT or SIGTERM,
// so the program can shut down in order. From then on the signals have their
// default effect again: a second one kills a shutdown that hangs, where
// signal.NotifyContext alone would keep swallowing them.
func SignalContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)
	return ctx, stop
}
