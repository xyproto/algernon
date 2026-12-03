package engine

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/xyproto/simplejwt"
)

func TestDefaultCookieSecretPersists(t *testing.T) {
	const leaked = "BpLnfgDsc2WD8F2qNfHK5a84jjJkwz"
	filename := filepath.Join(t.TempDir(), "first.db")
	first := &Config{boltFilename: filename}
	perm, err := first.DatabaseBackend()
	if err != nil {
		t.Fatal(err)
	}
	if first.cookieSecret == "" || first.cookieSecret == leaked {
		t.Fatalf("unexpected default cookie secret %q", first.cookieSecret)
	}
	if got := perm.UserState().CookieSecret(); got != first.cookieSecret {
		t.Errorf("userstate cookie secret = %q, want %q", got, first.cookieSecret)
	}
	perm.UserState().Host().Close()

	second := &Config{boltFilename: filename}
	if _, err := second.DatabaseBackend(); err != nil {
		t.Fatal(err)
	}
	if second.cookieSecret != first.cookieSecret {
		t.Errorf("cookie secret changed across restarts: %q != %q", second.cookieSecret, first.cookieSecret)
	}

	third := &Config{boltFilename: filepath.Join(t.TempDir(), "other.db")}
	if _, err := third.DatabaseBackend(); err != nil {
		t.Fatal(err)
	}
	if third.cookieSecret == first.cookieSecret {
		t.Error("two different databases got the same cookie secret")
	}
}

func TestTokenSecretAndExpiry(t *testing.T) {
	ac := &Config{boltFilename: filepath.Join(t.TempDir(), "tokens.db")}
	if _, err := ac.DatabaseBackend(); err != nil {
		t.Fatal(err)
	}
	token := simplejwt.SimpleGenerate("admin", 60)
	if simplejwt.SimpleValidate(token) != "admin" {
		t.Fatal("a generated token did not validate")
	}
	payload, err := simplejwt.Validate(token)
	if err != nil {
		t.Fatal(err)
	}
	remaining := time.Until(payload.Expires)
	if remaining < 30*time.Second || remaining > 2*time.Minute {
		t.Errorf("token expires in %v, want about 60 seconds", remaining)
	}
	simplejwt.SetSecret("your-secret-key")
	if simplejwt.SimpleValidate(token) != "" {
		t.Error("the token validated with the public default secret")
	}
	simplejwt.SetSecret(ac.cookieSecret)
}
