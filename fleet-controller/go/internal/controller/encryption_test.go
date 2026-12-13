package controller

import (
	"crypto/rand"
	"encoding/base64"
	"testing"
)

func TestFleetChartEncryption(t *testing.T) {
	key := func() string { var b [32]byte; rand.Read(b[:]); return base64.StdEncoding.EncodeToString(b[:]) }
	prev, current := key(), key()
	enc, err := fleetEncryptor(map[string]string{"PLATFORM_SECRET_ROOT_KEY": prev})
	if err != nil || enc == nil {
		t.Fatal("legacy key absent")
	}
	text, err := enc.Encrypt(t.Context(), "test", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	enc, err = fleetEncryptor(map[string]string{"ENCRYPTION_ROOT_KEY": current, "ENCRYPTION_ROOT_KEY_PREVIOUS": prev})
	if err != nil || enc == nil {
		t.Fatal("chart key absent")
	}
	if got, err := enc.Decrypt(t.Context(), text, "fixture"); err != nil || got != "test" {
		t.Fatal("prior key not available")
	}
	if _, err = fleetEncryptor(map[string]string{"ENCRYPTION_ROOT_KEY": "bad"}); err == nil {
		t.Fatal("invalid root accepted")
	}
}
