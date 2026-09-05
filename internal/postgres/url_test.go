package postgres

import "testing"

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
