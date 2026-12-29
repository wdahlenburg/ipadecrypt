package storeauth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestParseAppleRootRejectsDifferentCertificate(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()

	if _, err := parseAppleRoot(server.Certificate().Raw); err == nil || !strings.Contains(err.Error(), "SHA-256 fingerprint does not match") {
		t.Fatalf("expected fingerprint mismatch for valid DER, got %v", err)
	}
}

func TestAppleAuthTransport(t *testing.T) {
	const payload = "GrandSlam request body"

	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPost || string(body) != payload {
			t.Errorf("received %s with body %q, read error: %v", r.Method, body, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	for _, tc := range []struct {
		name       string
		host       string
		serverName string
		trusted    bool
		wantLoads  int
		wantOK     bool
	}{
		{"GrandSlam retries and caches", "gsa.apple.com", "example.com", false, 1, true},
		{"already trusted skips download", "gsa.apple.com", "example.com", true, 0, true},
		{"other hosts never use fallback", "example.com", "example.com", false, 0, false},
		{"hostname mismatch never retries", "gsa.apple.com", "wrong.example", true, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := requests.Load()
			roots := x509.NewCertPool()
			if tc.trusted {
				roots.AddCert(server.Certificate())
			}
			base := &http.Transport{
				TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: tc.serverName, MinVersion: tls.VersionTLS12},
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
				},
			}
			loads := 0
			transport := &appleAuthTransport{
				base: base,
				loadRoot: func(context.Context) (*x509.Certificate, error) {
					loads++
					return server.Certificate(), nil
				},
			}
			client := &http.Client{Transport: transport}
			defer client.CloseIdleConnections()

			for range 2 {
				response, err := client.Post("https://"+tc.host+"/grandslam/GsService2", "text/xml", strings.NewReader(payload))
				if !tc.wantOK {
					if err == nil {
						response.Body.Close()
						t.Fatal("unexpected success")
					}
					if tc.serverName == "wrong.example" {
						var hostname x509.HostnameError
						if !errors.As(err, &hostname) {
							t.Fatalf("expected hostname error, got %v", err)
						}
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				response.Body.Close()
				if response.StatusCode != http.StatusNoContent {
					t.Fatalf("unexpected status %s", response.Status)
				}
			}
			if loads != tc.wantLoads {
				t.Errorf("root loads = %d, want %d", loads, tc.wantLoads)
			}
			var wantRequests int32
			if tc.wantOK {
				wantRequests = 2
			}
			if got := requests.Load() - start; got != wantRequests {
				t.Errorf("server received %d requests, want %d", got, wantRequests)
			}
		})
	}
}
