package postgres

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestURLFromSecretEncodesGeneratedCredentials(t *testing.T) {
	raw := `{"username":"mar/user","password":"p@ss:word/with?x","host":"db.example","port":5432,"dbname":"mar"}`
	got, err := URLFromSecret(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := "postgres://mar%2Fuser:p%40ss%3Aword%2Fwith%3Fx@db.example:5432/mar?sslmode=verify-full&sslrootcert=%2Fetc%2Fssl%2Fcerts%2Frds-ca-bundle.pem"
	if got != want {
		t.Fatalf("url=%q want=%q", got, want)
	}
}

func TestURLFromSecretRejectsEmpty(t *testing.T) {
	if _, err := URLFromSecret(" "); err == nil {
		t.Fatal("empty secret was accepted")
	}
}

func TestURLFromSecretRequiresDatabaseName(t *testing.T) {
	if _, err := URLFromSecret(`{"username":"mar","password":"x","host":"db.example","port":5432}`); err == nil {
		t.Fatal("secret missing dbname was accepted")
	}
}

func TestURLFromSecretAcceptsStringPortAndDefault(t *testing.T) {
	got, err := URLFromSecret(`{"username":"mar","password":"x","host":"db.example","port":"5432","dbname":"mar"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !containsPort(got, "5432") {
		t.Fatalf("string port url=%q", got)
	}
	got, err = URLFromSecret(`{"username":"mar","password":"x","host":"db.example","dbname":"mar"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !containsPort(got, "5432") {
		t.Fatalf("default port url=%q", got)
	}
}

func TestURLFromSecretRejectsNonIntegerAndOutOfRangePorts(t *testing.T) {
	for _, raw := range []string{
		`{"username":"mar","password":"x","host":"db.example","port":5432.9,"dbname":"mar"}`,
		`{"username":"mar","password":"x","host":"db.example","port":0,"dbname":"mar"}`,
		`{"username":"mar","password":"x","host":"db.example","port":65536,"dbname":"mar"}`,
		`{"username":"mar","password":"x","host":"db.example","port":"5432.9","dbname":"mar"}`,
		`{"username":"mar","password":"x","host":"db.example","port":"abc","dbname":"mar"}`,
		`{"username":"mar","password":"x","host":"db.example","port":true,"dbname":"mar"}`,
	} {
		if _, err := URLFromSecret(raw); err == nil {
			t.Fatalf("invalid port was accepted: %s", raw)
		}
	}
}

func containsPort(url, port string) bool {
	return strings.Contains(url, ":"+port+"/")
}

func TestURLFromSecretEnforcesHostnameVerification(t *testing.T) {
	caPEM, _ := testGenerateCA(t, "db.example")
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	raw := `{"username":"mar","password":"x","host":"db.example","port":5432,"dbname":"mar"}`
	secretURL, err := URLFromSecret(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(secretURL, "sslmode=verify-full") {
		t.Fatalf("sslmode=verify-full missing: %s", secretURL)
	}
	if !strings.Contains(secretURL, "sslrootcert=") {
		t.Fatalf("sslrootcert missing: %s", secretURL)
	}

	// Substitute the test CA bundle path for configuration parsing check.
	testURL := strings.Replace(secretURL, url.QueryEscape(DefaultRDSCAPath), url.QueryEscape(caFile), 1)
	cfg, err := pgxpool.ParseConfig(testURL)
	if err != nil {
		t.Fatalf("ParseConfig err=%v", err)
	}
	if cfg.ConnConfig.TLSConfig == nil {
		t.Fatal("TLSConfig was not initialized")
	}
	if cfg.ConnConfig.TLSConfig.InsecureSkipVerify {
		t.Fatal("InsecureSkipVerify is true; hostname and certificate verification must be enforced")
	}
	if cfg.ConnConfig.TLSConfig.ServerName != "db.example" {
		t.Fatalf("ServerName=%q want db.example", cfg.ConnConfig.TLSConfig.ServerName)
	}
	if cfg.ConnConfig.TLSConfig.RootCAs == nil {
		t.Fatal("RootCAs was not populated from sslrootcert")
	}
}

func TestURLFromSecretMissingCARejected(t *testing.T) {
	raw := `{"username":"mar","password":"x","host":"db.example","port":5432,"dbname":"mar"}`
	secretURL, err := URLFromSecret(raw)
	if err != nil {
		t.Fatal(err)
	}
	missingURL := strings.Replace(secretURL, url.QueryEscape(DefaultRDSCAPath), "/nonexistent/rds-ca-bundle.pem", 1)
	_, parseErr := pgxpool.ParseConfig(missingURL)
	if parseErr == nil || !strings.Contains(parseErr.Error(), "unable to read CA file") {
		t.Fatalf("expected unable to read CA file, got %v", parseErr)
	}
}

func TestPostgresTLSRejectsUntrustedCAAndHostnameMismatch(t *testing.T) {
	trustedCAPEM, trustedPriv := testGenerateCA(t, "Trusted CA")
	untrustedCAPEM, untrustedPriv := testGenerateCA(t, "Untrusted CA")

	trustedCert := testGenerateServerCert(t, "127.0.0.1", trustedCAPEM, trustedPriv)
	untrustedCert := testGenerateServerCert(t, "127.0.0.1", untrustedCAPEM, untrustedPriv)
	mismatchCert := testGenerateServerCert(t, "127.0.0.2", trustedCAPEM, trustedPriv)

	trustedCAFile := filepath.Join(t.TempDir(), "trusted-ca.pem")
	if err := os.WriteFile(trustedCAFile, trustedCAPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	testCases := []struct {
		name       string
		cert       tls.Certificate
		wantError  string
		shouldPass bool
	}{
		{
			name:      "untrusted CA rejected",
			cert:      untrustedCert,
			wantError: "certificate signed by unknown authority",
		},
		{
			name:      "hostname mismatch rejected",
			cert:      mismatchCert,
			wantError: "certificate is valid for 127.0.0.2, not 127.0.0.1",
		},
		{
			name:       "trusted CA with matching hostname accepted",
			cert:       trustedCert,
			shouldPass: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()

			go func() {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				tlsConn := tls.Server(conn, &tls.Config{
					Certificates: []tls.Certificate{tc.cert},
				})
				_ = tlsConn.Handshake()
			}()

			port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
			secret, err := json.Marshal(secretFields{Username: "user", Password: "pass", Host: "127.0.0.1", Port: port, DBName: "mar"})
			if err != nil {
				t.Fatal(err)
			}
			u, err := URLFromSecret(string(secret))
			if err != nil {
				t.Fatal(err)
			}
			// Only the CA location differs from the production-generated URL.
			u = strings.Replace(u, url.QueryEscape(DefaultRDSCAPath), url.QueryEscape(trustedCAFile), 1)
			cfg, err := pgxpool.ParseConfig(u)
			if err != nil {
				t.Fatal(err)
			}

			rawConn, err := net.DialTimeout("tcp", "127.0.0.1:"+port, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer rawConn.Close()

			tlsClient := tls.Client(rawConn, cfg.ConnConfig.TLSConfig)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			handshakeErr := tlsClient.HandshakeContext(ctx)
			if tc.shouldPass {
				if handshakeErr != nil {
					t.Fatalf("expected success, got %v", handshakeErr)
				}
			} else {
				if handshakeErr == nil || !strings.Contains(handshakeErr.Error(), tc.wantError) {
					t.Fatalf("expected error containing %q, got %v", tc.wantError, handshakeErr)
				}
			}
		})
	}
}

func testGenerateCA(t *testing.T, commonName string) ([]byte, *ecdsa.PrivateKey) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), priv
}

func testGenerateServerCert(t *testing.T, host string, caPEM []byte, caPriv *ecdsa.PrivateKey) tls.Certificate {
	t.Helper()
	block, _ := pem.Decode(caPEM)
	caCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(host); ip != nil {
		template.IPAddresses = []net.IP{ip}
	} else {
		template.DNSNames = []string{host}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, caCert, &priv.PublicKey, caPriv)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyBytes, _ := x509.MarshalECPrivateKey(priv)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})
	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return tlsCert
}
