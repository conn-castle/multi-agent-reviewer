package postgres

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
)

// SecretJSONEnv is the injected Aurora secret JSON used by hosted finalizers.
const SecretJSONEnv = "MAR_DATABASE_SECRET"

type secretFields struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Host     string `json:"host"`
	Port     any    `json:"port"`
	DBName   string `json:"dbname"`
}

// URLFromSecret builds a postgres URL from an RDS-generated secret JSON object.
// Userinfo is URL-encoded so generated passwords remain valid.
func URLFromSecret(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("database secret is not configured")
	}
	var secret secretFields
	if err := json.Unmarshal([]byte(raw), &secret); err != nil {
		return "", fmt.Errorf("database secret is invalid")
	}
	if secret.Username == "" || secret.Password == "" || secret.Host == "" || secret.DBName == "" {
		return "", fmt.Errorf("database secret is invalid")
	}
	port := "5432"
	switch v := secret.Port.(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			port = strings.TrimSpace(v)
		}
	case float64:
		if v > 0 {
			port = fmt.Sprintf("%.0f", v)
		}
	}
	u := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(secret.Username, secret.Password),
		Host:   net.JoinHostPort(secret.Host, port),
		Path:   "/" + secret.DBName,
	}
	q := u.Query()
	q.Set("sslmode", "require")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// URLFromSecretEnv reads MAR_DATABASE_SECRET without logging it.
func URLFromSecretEnv() (string, error) {
	return URLFromSecret(os.Getenv(SecretJSONEnv))
}
