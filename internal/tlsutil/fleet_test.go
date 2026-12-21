package tlsutil

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

func ensure(t *testing.T, dir string, clients int, force bool) (FleetPaths, FleetPKIReport) {
	t.Helper()
	paths, report, err := EnsureFleetPKI(FleetPKIOptions{
		Dir:      dir,
		SANs:     []string{"127.0.0.1", "localhost"},
		Clients:  clients,
		ValidFor: 24 * time.Hour * 30,
		Force:    force,
	})
	if err != nil {
		t.Fatalf("EnsureFleetPKI: %v", err)
	}
	return paths, report
}

func TestClientCNRoundTrip(t *testing.T) {
	for _, n := range []int{1, 42, 1000, MaxFleetClients} {
		cn := ClientCN(n)
		if len(cn) != len(ClientCNPrefix)+ClientCNDigits {
			t.Fatalf("ClientCN(%d) = %q: wrong width", n, cn)
		}
		got, err := ParseClientCN(cn)
		if err != nil || got != n {
			t.Fatalf("ParseClientCN(%q) = %d, %v; want %d", cn, got, err, n)
		}
	}
	if ClientCN(1) != "client00001" {
		t.Fatalf("ClientCN(1) = %q", ClientCN(1))
	}
	for _, bad := range []string{"", "client", "client00000", "client1", "client000001", "Client00001", "device00001", "client0000a", "client-0001"} {
		if _, err := ParseClientCN(bad); err == nil {
			t.Errorf("ParseClientCN(%q) accepted", bad)
		}
	}
}

func TestEnsureFleetPKIIssuesAndReuses(t *testing.T) {
	dir := t.TempDir()
	paths, report := ensure(t, dir, 5, false)
	if !report.CACreated || !report.ServerIssued || report.ClientsIssued != 5 || report.ClientsReused != 0 {
		t.Fatalf("first run report = %+v", report)
	}

	roots, err := LoadCertPool(paths.CA)
	if err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 5; n++ {
		certFile, keyFile := paths.Client(n)
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			t.Fatalf("client %d: %v", n, err)
		}
		leaf, _ := x509.ParseCertificate(pair.Certificate[0])
		if leaf.Subject.CommonName != ClientCN(n) {
			t.Fatalf("client %d CN = %q", n, leaf.Subject.CommonName)
		}
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
			t.Fatalf("client %d does not chain for ClientAuth: %v", n, err)
		}
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err == nil {
			t.Fatalf("client %d cert must not be usable as a server cert", n)
		}
		if info, err := os.Stat(keyFile); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("client %d key mode = %v, %v; want 0600", n, info.Mode().Perm(), err)
		}
	}

	server, _ := tls.LoadX509KeyPair(paths.Server, paths.ServerKey)
	leaf, _ := x509.ParseCertificate(server.Certificate[0])
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "127.0.0.1"}); err != nil {
		t.Fatalf("server cert does not verify for 127.0.0.1: %v", err)
	}

	// Second run: nothing to do.
	_, report = ensure(t, dir, 5, false)
	if report.CACreated || report.ServerIssued || report.ClientsIssued != 0 || report.ClientsReused != 5 {
		t.Fatalf("idempotent run report = %+v", report)
	}

	// Growing the fleet issues only the new devices under the same CA.
	caBefore, _ := os.ReadFile(paths.CA)
	_, report = ensure(t, dir, 8, false)
	if report.CACreated || report.ClientsIssued != 3 || report.ClientsReused != 5 {
		t.Fatalf("grow run report = %+v", report)
	}
	caAfter, _ := os.ReadFile(paths.CA)
	if string(caBefore) != string(caAfter) {
		t.Fatal("growing the fleet replaced the CA")
	}

	// A damaged device cert is reissued, the rest are kept.
	certFile, _ := paths.Client(2)
	if err := os.WriteFile(certFile, []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, report = ensure(t, dir, 8, false)
	if report.ClientsIssued != 1 || report.ClientsReused != 7 {
		t.Fatalf("repair run report = %+v", report)
	}

	// Force replaces the CA and therefore every leaf.
	_, report = ensure(t, dir, 8, true)
	if !report.CACreated || !report.ServerIssued || report.ClientsIssued != 8 {
		t.Fatalf("forced run report = %+v", report)
	}
}

func TestEnsureFleetPKIRefusesHalfACA(t *testing.T) {
	dir := t.TempDir()
	paths, _ := ensure(t, dir, 1, false)
	if err := os.Remove(paths.CAKey); err != nil {
		t.Fatal(err)
	}
	_, _, err := EnsureFleetPKI(FleetPKIOptions{Dir: dir, SANs: []string{"127.0.0.1"}, Clients: 1, ValidFor: time.Hour})
	if err == nil || !strings.Contains(err.Error(), CAKeyFile) {
		t.Fatalf("expected an error naming the missing CA key, got %v", err)
	}
}

func TestEnsureFleetPKIValidation(t *testing.T) {
	cases := []FleetPKIOptions{
		{Dir: t.TempDir(), SANs: []string{"127.0.0.1"}, Clients: 1, ValidFor: 0},
		{Dir: t.TempDir(), SANs: []string{"127.0.0.1"}, Clients: -1, ValidFor: time.Hour},
		{Dir: t.TempDir(), SANs: []string{"127.0.0.1"}, Clients: MaxFleetClients + 1, ValidFor: time.Hour},
		{Dir: t.TempDir(), SANs: nil, Clients: 1, ValidFor: time.Hour},
	}
	for i, opts := range cases {
		if _, _, err := EnsureFleetPKI(opts); err == nil {
			t.Errorf("case %d: expected an error for %+v", i, opts)
		}
	}
}

// handshake runs a real TLS 1.3 handshake over loopback TCP and returns the
// server-side error (the client may think it succeeded: in TLS 1.3 the client
// finishes before the server has checked its certificate).
func handshake(t *testing.T, serverConf, clientConf *tls.Config) error {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	result := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			result <- err
			return
		}
		defer conn.Close()
		srv := tls.Server(conn, serverConf)
		_ = srv.SetDeadline(time.Now().Add(5 * time.Second))
		result <- srv.Handshake()
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	cli := tls.Client(conn, clientConf)
	_ = cli.SetDeadline(time.Now().Add(5 * time.Second))
	_ = cli.Handshake()
	return <-result
}

func TestMutualTLSAcceptsDevicesAndRejectsEveryoneElse(t *testing.T) {
	dir := t.TempDir()
	paths, _ := ensure(t, dir, 2, false)
	serverConf, err := LoadMutualServerTLS(paths.Server, paths.ServerKey, paths.CA)
	if err != nil {
		t.Fatal(err)
	}
	roots, _ := LoadCertPool(paths.CA)
	withServerName := func(c *tls.Config) *tls.Config { c.ServerName = "127.0.0.1"; return c }

	// A device with its own cert gets in.
	certFile, keyFile := paths.Client(1)
	device, err := LoadClientIdentityTLS(paths.CA, certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := handshake(t, serverConf, withServerName(device)); err != nil {
		t.Fatalf("device handshake failed: %v", err)
	}

	// No client certificate.
	anon := withServerName(&tls.Config{RootCAs: roots, NextProtos: []string{ALPNHTTP1}, MinVersion: tls.VersionTLS13})
	if err := handshake(t, serverConf, anon); err == nil {
		t.Fatal("handshake without a client cert succeeded")
	}

	// A device cert from some other CA.
	otherDir := t.TempDir()
	otherPaths, _ := ensure(t, otherDir, 1, false)
	otherCert, otherKey := otherPaths.Client(1)
	foreign, _ := tls.LoadX509KeyPair(otherCert, otherKey)
	if err := handshake(t, serverConf, withServerName(NewClientIdentityTLS(roots, foreign))); err == nil {
		t.Fatal("handshake with a foreign-CA cert succeeded")
	}

	// A cert from the right CA whose CN is not a device identity.
	ca, caKey, err := loadCA(paths)
	if err != nil {
		t.Fatal(err)
	}
	intruderCert, intruderKey := dir+"/intruder.pem", dir+"/intruder.key"
	tmpl := leafTemplate("intruder", time.Now(), time.Hour, x509.ExtKeyUsageClientAuth)
	if err := issueLeaf(tmpl, ca, caKey, intruderCert, intruderKey); err != nil {
		t.Fatal(err)
	}
	intruder, _ := tls.LoadX509KeyPair(intruderCert, intruderKey)
	err = handshake(t, serverConf, withServerName(NewClientIdentityTLS(roots, intruder)))
	if err == nil || !strings.Contains(err.Error(), "not a fleet device identity") {
		t.Fatalf("intruder CN: want identity rejection, got %v", err)
	}

	// The server cert carries ServerAuth only, so it cannot log in as a device.
	serverPair, _ := tls.LoadX509KeyPair(paths.Server, paths.ServerKey)
	if err := handshake(t, serverConf, withServerName(NewClientIdentityTLS(roots, serverPair))); err == nil {
		t.Fatal("handshake presenting the server cert as a client cert succeeded")
	}

	// And the device refuses a server it does not trust.
	otherServer, _ := LoadMutualServerTLS(otherPaths.Server, otherPaths.ServerKey, otherPaths.CA)
	var certErr *tls.CertificateVerificationError
	cliErr := func() error {
		ln, _ := net.Listen("tcp", "127.0.0.1:0")
		defer ln.Close()
		go func() {
			if c, err := ln.Accept(); err == nil {
				_ = tls.Server(c, otherServer).Handshake()
				c.Close()
			}
		}()
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			return err
		}
		defer c.Close()
		return tls.Client(c, withServerName(device.Clone())).Handshake()
	}()
	if !errors.As(cliErr, &certErr) {
		t.Fatalf("device trusted a server from another CA: %v", cliErr)
	}
}
