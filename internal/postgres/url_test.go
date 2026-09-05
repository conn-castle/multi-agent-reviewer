package postgres

import (
	"strings"
	"testing"
)

func TestURLFromSecretEncodesGeneratedCredentials(t *testing.T) {
	raw := `{"username":"mar/user","password":"p@ss:word/with?x","host":"db.example","port":5432,"dbname":"mar"}`
	got, err := URLFromSecret(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := "postgres://mar%2Fuser:p%40ss%3Aword%2Fwith%3Fx@db.example:5432/mar?sslmode=require"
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
