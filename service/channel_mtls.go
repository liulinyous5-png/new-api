package service

import (
	"cmp"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

// Channels opt in to the client identity loaded at process startup.
var tailinMTLSProfile = sync.OnceValues(loadTailinMTLSProfile)

type channelMTLSProfile struct {
	tlsConfig *tls.Config
	notBefore time.Time
	notAfter  time.Time

	mu      sync.Mutex
	clients map[HTTPTransportPolicy]*http.Client
}

func loadTailinMTLSProfile() (*channelMTLSProfile, error) {
	profile := &channelMTLSProfile{clients: make(map[HTTPTransportPolicy]*http.Client)}
	cert, err := tls.LoadX509KeyPair(os.Getenv("TAILIN_MTLS_CERT_FILE"), os.Getenv("TAILIN_MTLS_KEY_FILE"))
	if err != nil {
		return nil, errors.New("could not load the Tailin mTLS client certificate and key")
	}
	// Check the validity of the whole supplied chain, including on reused
	// connections where TLS will not perform a new handshake for each request.
	for _, der := range cert.Certificate {
		part, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, errors.New("invalid Tailin mTLS client certificate chain")
		}
		if part.NotBefore.After(profile.notBefore) {
			profile.notBefore = part.NotBefore
		}
		if profile.notAfter.IsZero() || part.NotAfter.Before(profile.notAfter) {
			profile.notAfter = part.NotAfter
		}
	}
	config := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
	if caFile := os.Getenv("TAILIN_MTLS_CA_FILE"); caFile != "" {
		pem, err := os.ReadFile(caFile)
		roots := x509.NewCertPool()
		if err != nil || !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("could not load the Tailin mTLS upstream CA bundle")
		}
		config.RootCAs = roots
	}
	profile.tlsConfig = config
	return profile, nil
}

func getChannelMTLSClient(rawProxyURL string, settings dto.ChannelSettings, policy HTTPTransportPolicy) (*http.Client, error) {
	if settings.MTLSProfile != dto.MTLSProfileTailin {
		return nil, errors.New("unknown channel mTLS profile")
	}
	if rawProxyURL != "" || strings.TrimSpace(settings.Proxy) != "" {
		return nil, errors.New("channel mTLS requires a direct connection")
	}
	if policy.TLSInsecureSkipVerify || common.TLSInsecureSkipVerify {
		return nil, errors.New("channel mTLS requires server certificate verification")
	}
	profile, err := tailinMTLSProfile()
	if err != nil {
		return nil, err
	}
	profile.mu.Lock()
	defer profile.mu.Unlock()
	if client := profile.clients[policy]; client != nil {
		return client, nil
	}
	// net/http pools connections by destination. Keep these transports
	// separate from ordinary channels, even for the same upstream.
	client := newHTTPClientFromTransportFactory(policy, func() *http.Transport {
		tr := newRelayHTTPTransport()
		tr.Proxy = nil
		tr.TLSClientConfig = profile.tlsConfig.Clone()
		return tr
	})
	client.Transport = &channelMTLSTransport{profile: profile, transport: client.Transport}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	profile.clients[policy] = client
	return client, nil
}

type channelMTLSTransport struct {
	profile   *channelMTLSProfile
	transport http.RoundTripper
}

func (t *channelMTLSTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.validateRequest(req); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return t.transport.RoundTrip(req)
}

func (t *channelMTLSTransport) validateRequest(req *http.Request) error {
	if req.URL == nil || req.URL.Scheme != "https" || req.URL.Hostname() == "" || req.URL.Opaque != "" || req.URL.User != nil {
		return errors.New("channel mTLS requires an HTTPS upstream URL without user information")
	}
	// An explicit Host must still refer to the endpoint authenticated by TLS.
	if req.Host != "" && req.Host != req.URL.Host {
		host, err := url.Parse("https://" + req.Host)
		if err != nil || host.Host != req.Host || !strings.EqualFold(host.Hostname(), req.URL.Hostname()) ||
			cmp.Or(host.Port(), "443") != cmp.Or(req.URL.Port(), "443") {
			return errors.New("channel mTLS requires the Host header to match the upstream URL")
		}
	}
	if proxyURL, err := http.ProxyFromEnvironment(req); err != nil || proxyURL != nil {
		return errors.New("channel mTLS requires a direct connection; check NO_PROXY")
	}
	if now := time.Now(); now.Before(t.profile.notBefore) || !now.Before(t.profile.notAfter) {
		return errors.New("Tailin mTLS client certificate is outside its validity period")
	}
	return nil
}

func (t *channelMTLSTransport) CloseIdleConnections() {
	closeIdleConnections(t.transport)
}
