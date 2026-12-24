package tcpinfo

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

func TestReadOnALoopbackConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			_, _ = io.Copy(io.Discard, c)
			c.Close()
		}
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write(make([]byte, 64<<10)); err != nil {
		t.Fatal(err)
	}

	info, ok := Read(c)
	if ok != Supported() {
		t.Fatalf("Read ok = %v, Supported = %v", ok, Supported())
	}
	if ok && info.SegsOut == 0 {
		t.Errorf("no segments counted after a 64 KiB write: %+v", info)
	}
	if _, ok := Read(nil); ok {
		t.Error("Read(nil) should report false")
	}
}

func TestWatchStopsWhenTheConnectionCloses(t *testing.T) {
	a, b := net.Pipe() // not TCP: Watch must return straight away
	defer b.Close()
	done := make(chan struct{})
	go func() {
		Watch(context.Background(), a, 10*time.Millisecond, func(_, _ Info) {})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Watch kept running on a non-TCP connection")
	}
}
