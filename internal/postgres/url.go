package postgres

import (
	"encoding/json"
	"math"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

// SecretJSONEnv is the injected Aurora secret JSON used by the hosted Publish task.
const SecretJSONEnv = "MAR_DATABASE_SECRET"

type secretFields struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Host     string `json:"host"`
	Port     any    `json:"port"`
	DBName   string `json:"dbname"`
}

// DefaultRDSCAPath is the pinned Amazon RDS Global CA bundle location in trusted images.
// Upgrading the bundle requires pinning the verified SHA256 digest in docker/Dockerfile
// from https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem.
const DefaultRDSCAPath = "/etc/ssl/certs/rds-ca-bundle.pem"

// URLFromSecret builds a postgres URL from an RDS-generated secret JSON object.
// Userinfo is URL-encoded so generated passwords remain valid. The connection
// enforces sslmode=verify-full authenticated by the trusted Amazon RDS CA bundle.
func URLFromSecret(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", failure.New("database secret is not configured")
	}
	var secret secretFields
	if err := json.Unmarshal([]byte(raw), &secret); err != nil {
		return "", failure.New("database secret is invalid")
	}
	if secret.Username == "" || secret.Password == "" || secret.Host == "" || secret.DBName == "" {
		return "", failure.New("database secret is invalid")
	}
	port, err := secretPort(secret.Port)
	if err != nil {
		return "", err
	}
	u := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(secret.Username, secret.Password),
		Host:   net.JoinHostPort(secret.Host, port),
		Path:   "/" + secret.DBName,
	}
	q := u.Query()
	q.Set("sslmode", "verify-full")
	q.Set("sslrootcert", DefaultRDSCAPath)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func secretPort(value any) (string, error) {
	switch v := value.(type) {
	case nil:
		return "5432", nil
	case string:
		port := strings.TrimSpace(v)
		if port == "" {
			return "5432", nil
		}
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", failure.New("database secret is invalid")
		}
		return strconv.Itoa(n), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || v < 1 || v > 65535 {
			return "", failure.New("database secret is invalid")
		}
		return strconv.Itoa(int(v)), nil
	default:
		return "", failure.New("database secret is invalid")
	}
}

// URLFromSecretEnv reads MAR_DATABASE_SECRET without logging it.
func URLFromSecretEnv() (string, error) {
	return URLFromSecret(os.Getenv(SecretJSONEnv))
}
