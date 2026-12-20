package tlsutil

// Fleet PKI for the WebSocket (wss://) fleet.
//
// Unlike GenerateLocal, which mints a throwaway CA + server leaf for the QUIC
// stack, the fleet PKI behaves like a small device CA:
//
//   - one long-lived CA (ca.pem / ca.key) that is reused across runs,
//   - one server leaf (server.pem / server.key) with the ServerAuth EKU,
//   - one client leaf per device (clients/client00001.pem / .key, ...) with the
//     ClientAuth EKU and the device identity as the certificate CommonName.
//
// The server requires and verifies a client certificate (mutual TLS) and takes
// the device identity from the verified CN, so a device cannot claim to be
// another device by editing a message field.
//
// EnsureFleetPKI is idempotent: it loads what already exists, verifies it
// against the CA, and only issues what is missing or invalid. Growing the fleet
// from 1000 to 2000 devices issues 1000 new certs and leaves the rest alone.

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// FleetClientDir is the sub-directory holding per-device client leaves.
	FleetClientDir = "clients"

	// ClientCNPrefix and ClientCNDigits define the device identity scheme:
	// client00001 … client99999.
	ClientCNPrefix = "client"
	ClientCNDigits = 5

	// MaxFleetClients is the largest device number the CN scheme can express.
	MaxFleetClients = 99999

	// ALPNHTTP1 is negotiated on wss:// connections. RFC 6455 upgrades ride
	// HTTP/1.1, which is also what makes every WebSocket its own TCP + TLS
	// connection (no multiplexing, unlike the QUIC side of quixiot).
	ALPNHTTP1 = "http/1.1"

	fleetCACommonName     = "quixiot-ws-fleet-ca"
	fleetServerCommonName = "quixiot-ws-server"
)

// ClientCN returns the certificate CommonName for device n (1-based):
// ClientCN(1) == "client00001".
func ClientCN(n int) string {
	return fmt.Sprintf("%s%0*d", ClientCNPrefix, ClientCNDigits, n)
}

// ParseClientCN validates a device CommonName and returns its device number.
// It accepts exactly "client" followed by five digits, with a value >= 1.
func ParseClientCN(cn string) (int, error) {
	digits, ok := strings.CutPrefix(cn, ClientCNPrefix)
	if !ok || len(digits) != ClientCNDigits {
		return 0, fmt.Errorf("tlsutil: %q is not a fleet device identity (want %s)", cn, ClientCN(1))
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("tlsutil: %q is not a fleet device identity (want %s)", cn, ClientCN(1))
	}
	return n, nil
}

// FleetPaths is the on-disk layout of a fleet PKI directory.
type FleetPaths struct {
	Dir       string
	CA        string
	CAKey     string
	Server    string
	ServerKey string
	ClientDir string
}

// FleetPathsIn returns the layout EnsureFleetPKI writes inside dir.
func FleetPathsIn(dir string) FleetPaths {
	return FleetPaths{
		Dir:       dir,
		CA:        filepath.Join(dir, CAFile),
		CAKey:     filepath.Join(dir, CAKeyFile),
		Server:    filepath.Join(dir, ServerFile),
		ServerKey: filepath.Join(dir, ServerKeyFile),
		ClientDir: filepath.Join(dir, FleetClientDir),
	}
}

// Client returns the cert and key paths for device n.
func (p FleetPaths) Client(n int) (certFile, keyFile string) {
	base := filepath.Join(p.ClientDir, ClientCN(n))
	return base + ".pem", base + ".key"
}

// FleetPKIOptions configures EnsureFleetPKI.
type FleetPKIOptions struct {
	// Dir is the output directory (e.g. var/certs/ws).
	Dir string
	// SANs for the server leaf; IPs become IP SANs, everything else DNS SANs.
	SANs []string
	// Clients is how many device certs (client00001..clientNNNNN) must exist.
	Clients int
	// ValidFor is the validity of newly issued leaves. A new CA gets 10x, capped
	// at 10 years.
	ValidFor time.Duration
	// Force discards the existing CA and reissues everything.
	Force bool
}

// FleetPKIReport says what EnsureFleetPKI did.
type FleetPKIReport struct {
	CACreated     bool
	ServerIssued  bool
	ClientsIssued int
	ClientsReused int
}

// EnsureFleetPKI makes sure dir holds a fleet CA, a server leaf, and
// opts.Clients device leaves, issuing only what is missing or no longer valid.
func EnsureFleetPKI(opts FleetPKIOptions) (FleetPaths, FleetPKIReport, error) {
	var report FleetPKIReport
	if opts.ValidFor <= 0 {
		return FleetPaths{}, report, fmt.Errorf("tlsutil: validity must be positive: %s", opts.ValidFor)
	}
	if opts.Clients < 0 || opts.Clients > MaxFleetClients {
		return FleetPaths{}, report, fmt.Errorf("tlsutil: clients must be 0..%d, got %d", MaxFleetClients, opts.Clients)
	}
	sans, err := normalizeSANs(opts.SANs)
	if err != nil {
		return FleetPaths{}, report, err
	}
	paths := FleetPathsIn(opts.Dir)
	if err := os.MkdirAll(paths.ClientDir, 0o755); err != nil {
		return FleetPaths{}, report, fmt.Errorf("tlsutil: mkdir %s: %w", paths.ClientDir, err)
	}

	now := time.Now()

	// 1. The CA. Reuse it unless forced; a new CA invalidates every leaf, which
	//    the per-leaf verification below then notices and reissues.
	var ca *x509.Certificate
	var caKey *ecdsa.PrivateKey
	if !opts.Force {
		ca, caKey, err = loadCA(paths)
		if err != nil {
			return FleetPaths{}, report, err
		}
	}
	if ca == nil {
		ca, caKey, err = createFleetCA(paths, now, opts.ValidFor)
		if err != nil {
			return FleetPaths{}, report, err
		}
		report.CACreated = true
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)

	// 2. The server leaf.
	if !leafValid(paths.Server, paths.ServerKey, roots, x509.ExtKeyUsageServerAuth, now) {
		tmpl := leafTemplate(fleetServerCommonName, now, opts.ValidFor, x509.ExtKeyUsageServerAuth)
		for _, s := range sans {
			if ip := net.ParseIP(s); ip != nil {
				tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
			} else {
				tmpl.DNSNames = append(tmpl.DNSNames, s)
			}
		}
		if err := issueLeaf(tmpl, ca, caKey, paths.Server, paths.ServerKey); err != nil {
			return FleetPaths{}, report, err
		}
		report.ServerIssued = true
	}

	// 3. One client leaf per device. ECDSA P-256 keygen + signing is ~0.1 ms,
	//    so 1000 devices take well under a second even serially.
	for n := 1; n <= opts.Clients; n++ {
		certFile, keyFile := paths.Client(n)
		if leafValid(certFile, keyFile, roots, x509.ExtKeyUsageClientAuth, now) {
			report.ClientsReused++
			continue
		}
		tmpl := leafTemplate(ClientCN(n), now, opts.ValidFor, x509.ExtKeyUsageClientAuth)
		if err := issueLeaf(tmpl, ca, caKey, certFile, keyFile); err != nil {
			return FleetPaths{}, report, err
		}
		report.ClientsIssued++
	}
	return paths, report, nil
}

// LoadCertPool reads a PEM bundle into a fresh pool.
func LoadCertPool(caFile string) (*x509.CertPool, error) {
	data, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("tlsutil: read ca %s: %w", caFile, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("tlsutil: no PEM certificates in %s", caFile)
	}
	return pool, nil
}

// LoadMutualServerTLS returns a server config for wss:// that requires a client
// certificate signed by clientCAFile and whose CN is a fleet device identity.
// TLS 1.3 only; ALPN http/1.1.
func LoadMutualServerTLS(certFile, keyFile, clientCAFile string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("tlsutil: load server pair: %w", err)
	}
	pool, err := LoadCertPool(clientCAFile)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		NextProtos:   []string{ALPNHTTP1},
		MinVersion:   tls.VersionTLS13,
		// VerifyConnection runs after chain verification (and on resumed
		// sessions too), so this is the place for identity policy: a valid
		// chain is not enough, the CN must name a device.
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("tlsutil: client certificate required")
			}
			_, err := ParseClientCN(cs.PeerCertificates[0].Subject.CommonName)
			return err
		},
	}, nil
}

// NewClientIdentityTLS returns a client config that presents cert, trusts only
// roots, and keeps a one-entry session cache so reconnects can use TLS 1.3
// resumption instead of a full handshake.
func NewClientIdentityTLS(roots *x509.CertPool, cert tls.Certificate) *tls.Config {
	return &tls.Config{
		RootCAs:            roots,
		Certificates:       []tls.Certificate{cert},
		NextProtos:         []string{ALPNHTTP1},
		MinVersion:         tls.VersionTLS13,
		ClientSessionCache: tls.NewLRUClientSessionCache(1),
	}
}

// LoadClientIdentityTLS is NewClientIdentityTLS reading everything from disk.
func LoadClientIdentityTLS(caFile, certFile, keyFile string) (*tls.Config, error) {
	roots, err := LoadCertPool(caFile)
	if err != nil {
		return nil, err
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("tlsutil: load client pair %s: %w", certFile, err)
	}
	return NewClientIdentityTLS(roots, cert), nil
}

func createFleetCA(paths FleetPaths, now time.Time, validFor time.Duration) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("tlsutil: ca key: %w", err)
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, nil, err
	}
	caValid := 10 * validFor
	if limit := 10 * 365 * 24 * time.Hour; caValid > limit {
		caValid = limit
	}
	tmpl := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: fleetCACommonName, Organization: []string{"quixiot"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(caValid),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true, // leaves only; no intermediates
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, key.Public(), key)
	if err != nil {
		return nil, nil, fmt.Errorf("tlsutil: sign ca: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, fmt.Errorf("tlsutil: parse ca: %w", err)
	}
	if err := writeCertPEM(paths.CA, der, 0o644); err != nil {
		return nil, nil, err
	}
	if err := writeECKeyPEM(paths.CAKey, key, 0o600); err != nil {
		return nil, nil, err
	}
	return cert, key, nil
}

// loadCA returns (nil, nil, nil) when no CA exists yet, and an error when only
// half of it exists or it cannot be parsed — silently replacing a CA would
// orphan every device cert it signed.
func loadCA(paths FleetPaths) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	certPEM, certErr := os.ReadFile(paths.CA)
	keyPEM, keyErr := os.ReadFile(paths.CAKey)
	if errors.Is(certErr, fs.ErrNotExist) && errors.Is(keyErr, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if certErr != nil {
		return nil, nil, fmt.Errorf("tlsutil: read %s: %w", paths.CA, certErr)
	}
	if keyErr != nil {
		return nil, nil, fmt.Errorf("tlsutil: read %s: %w", paths.CAKey, keyErr)
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, nil, fmt.Errorf("tlsutil: load fleet ca (use --force-certs to replace it): %w", err)
	}
	cert, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, nil, fmt.Errorf("tlsutil: parse fleet ca: %w", err)
	}
	key, ok := pair.PrivateKey.(*ecdsa.PrivateKey)
	if !ok || !cert.IsCA {
		return nil, nil, fmt.Errorf("tlsutil: %s is not an ECDSA CA (use --force-certs to replace it)", paths.CA)
	}
	return cert, key, nil
}

func leafTemplate(cn string, now time.Time, validFor time.Duration, eku x509.ExtKeyUsage) *x509.Certificate {
	return &x509.Certificate{
		Subject:               pkix.Name{CommonName: cn, Organization: []string{"quixiot"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(validFor),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{eku},
		BasicConstraintsValid: true,
	}
}

func issueLeaf(tmpl, ca *x509.Certificate, caKey crypto.Signer, certFile, keyFile string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("tlsutil: leaf key %s: %w", tmpl.Subject.CommonName, err)
	}
	if tmpl.SerialNumber, err = randomSerial(); err != nil {
		return err
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, key.Public(), caKey)
	if err != nil {
		return fmt.Errorf("tlsutil: sign leaf %s: %w", tmpl.Subject.CommonName, err)
	}
	// Key first: a cert without its key is useless, and leafValid rejects it.
	if err := writeECKeyPEM(keyFile, key, 0o600); err != nil {
		return err
	}
	return writeCertPEM(certFile, der, 0o644)
}

// leafValid reports whether certFile/keyFile form a matching pair that chains
// to roots for eku and is not about to expire.
func leafValid(certFile, keyFile string, roots *x509.CertPool, eku x509.ExtKeyUsage, now time.Time) bool {
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return false
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return false
	}
	if now.Add(24 * time.Hour).After(leaf.NotAfter) {
		return false
	}
	_, err = leaf.Verify(x509.VerifyOptions{
		Roots:       roots,
		CurrentTime: now,
		KeyUsages:   []x509.ExtKeyUsage{eku},
	})
	return err == nil
}
