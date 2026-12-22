package main

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"testing"
)

func TestOnlyPrivateTESTListener(t *testing.T) {
	for _, v := range []struct {
		environment, listen string
		allowed             bool
	}{
		{"test", "127.0.0.1:9443", true},
		{"test", "10.1.1.1:9443", true},
		{"prod", "127.0.0.1:9443", false},
		{"test", "0.0.0.0:9443", false},
		{"test", "[::]:9443", false},
		{"test", "example.com:9443", false},
		{"test", "8.8.8.8:9443", false},
		{"test", "10.1.1.1:0", false},
	} {
		cfg := config{Environment: v.environment, Listen: v.listen}
		s, err := cfg.server(x509.NewCertPool(), http.NotFoundHandler())
		if (err == nil) != v.allowed {
			t.Fatalf("%+v err %v", v, err)
		}
		if err == nil && (s.TLSConfig.ClientAuth != tls.RequireAndVerifyClientCert || s.TLSConfig.MinVersion < tls.VersionTLS13 || s.ReadTimeout <= 0 || s.WriteTimeout <= 0) {
			t.Fatal("listener lacks mutual TLS or deadlines")
		}
	}
}

func TestDatabaseRequiresVerifiedRemoteTLS(t *testing.T) {
	t.Setenv("PGSSLMODE", "verify-full")
	for _, v := range []struct {
		url string
		ok  bool
	}{
		{"postgresql://db.example.com/test", false},
		{"postgresql://db.example.com/test?sslmode=disable", false},
		{"postgresql://db.example.com/test?sslmode=disable&sslmode=verify-full", false},
		{"postgresql://db.example.com/test?sslmode=require", false},
		{"postgresql://db.example.com/test?sslmode=verify-full", true},
		{"postgresql:///test?host=/var/run/postgresql&sslmode=disable", true},
	} {
		_, err := databaseConfig(v.url)
		if (err == nil) != v.ok {
			t.Fatalf("%s got %v", v.url, err)
		}
	}
}
