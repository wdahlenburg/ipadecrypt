//nolint:wsl // Trust setup follows certificate validation order.
package storeauth

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	// Apple publishes this certificate as "Apple Inc. Root" at
	// https://www.apple.com/certificateauthority/. To verify its DER fingerprint:
	//
	//	curl -fsS https://www.apple.com/appleca/AppleIncRootCertificate.cer |
	//	  openssl x509 -inform DER -noout -sha256 -fingerprint
	appleRootSHA256 = "b0b1730ecbc7ff4505142c49f1295e6eda6bcaed7e2c68c5be91b5a11001f024"
	appleRootURL    = "https://www.apple.com/appleca/AppleIncRootCertificate.cer"
	rootSizeLimit   = 64 << 10
)

// NewHTTPClient returns the isolated client used for Apple authentication.
func NewHTTPClient(jar http.CookieJar) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}

	return &http.Client{
		Transport: &appleAuthTransport{base: transport, loadRoot: downloadAppleRoot},
		Jar:       jar,
		Timeout:   30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type appleAuthTransport struct {
	base     *http.Transport
	loadRoot func(context.Context) (*x509.Certificate, error)

	mu       sync.Mutex
	fallback *http.Transport
}

func (t *appleAuthTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme != "https" || request.URL.Host != "gsa.apple.com" {
		return t.base.RoundTrip(request)
	}

	t.mu.Lock()
	fallback := t.fallback
	t.mu.Unlock()
	if fallback != nil {
		return fallback.RoundTrip(request)
	}

	response, err := t.base.RoundTrip(request)
	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) {
		return response, err
	}
	if request.Body != nil && request.GetBody == nil {
		return nil, err
	}

	fallback, err = t.grandSlamTransport(request.Context())
	if err != nil {
		return nil, err
	}
	retry := request.Clone(request.Context())
	if request.Body != nil {
		retry.Body, err = request.GetBody()
		if err != nil {
			return nil, fmt.Errorf("replay GrandSlam request: %w", err)
		}
	}

	return fallback.RoundTrip(retry)
}

func (t *appleAuthTransport) grandSlamTransport(ctx context.Context) (*http.Transport, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.fallback == nil {
		root, err := t.loadRoot(ctx)
		if err != nil {
			return nil, err
		}

		roots := x509.NewCertPool()
		roots.AddCert(root)
		fallback := t.base.Clone()
		fallback.TLSClientConfig.RootCAs = roots
		t.fallback = fallback
	}

	return t.fallback, nil
}

func (t *appleAuthTransport) CloseIdleConnections() {
	t.base.CloseIdleConnections()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fallback != nil {
		t.fallback.CloseIdleConnections()
	}
}

func downloadAppleRoot(ctx context.Context) (*x509.Certificate, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, appleRootURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create Apple root request: %w", err)
	}

	downloader := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}},
		Timeout:   15 * time.Second,
		CheckRedirect: func(request *http.Request, _ []*http.Request) error {
			if request.URL.Scheme != "https" || request.URL.Host != "www.apple.com" {
				return errors.New("apple root redirect is not trusted")
			}

			return nil
		},
	}

	defer downloader.CloseIdleConnections()

	response, err := downloader.Do(request)
	if err != nil {
		return nil, fmt.Errorf("download Apple root: %w", err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download Apple root: HTTP %d", response.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(response.Body, rootSizeLimit+1))
	if err != nil {
		return nil, fmt.Errorf("read Apple root: %w", err)
	}
	if len(data) > rootSizeLimit {
		return nil, errors.New("apple root exceeds size limit")
	}

	return parseAppleRoot(data)
}

func parseAppleRoot(data []byte) (*x509.Certificate, error) {
	fingerprint := sha256.Sum256(data)
	if hex.EncodeToString(fingerprint[:]) != appleRootSHA256 {
		return nil, errors.New("downloaded Apple root SHA-256 fingerprint does not match")
	}

	certificate, err := x509.ParseCertificate(data)
	if err != nil {
		return nil, fmt.Errorf("parse Apple root: %w", err)
	}

	return certificate, nil
}
