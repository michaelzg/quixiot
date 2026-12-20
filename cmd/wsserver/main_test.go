package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenCertsIssuesOneCertPerDevice(t *testing.T) {
	dir := t.TempDir()
	if err := run([]string{"--gen-certs", "--cert-dir", dir, "--clients", "3", "--log-level", "error"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ca.pem", "server.pem", "clients/client00001.pem", "clients/client00003.key"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("missing %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "clients", "client00004.pem")); err == nil {
		t.Error("issued more certs than asked for")
	}
}

func TestRejectsBadCommandMix(t *testing.T) {
	err := run([]string{"--cert-dir", t.TempDir(), "--command-mix", "dance=1", "--log-level", "error"})
	if err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("want unknown command error, got %v", err)
	}
}

func TestServeNeedsThePKI(t *testing.T) {
	err := run([]string{"--cert-dir", t.TempDir(), "--metrics-addr", "", "--log-level", "error"})
	if err == nil || !strings.Contains(err.Error(), "make ws-certs") {
		t.Fatalf("want a hint to run make ws-certs, got %v", err)
	}
}
