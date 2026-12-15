package service

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

// Credentials and their allowed destinations form a single deployment secret.
// Replacing them takes effect on the next process start.
var tailinMTLSProfile = sync.OnceValues(loadTailinMTLSProfile)

type channelMTLSProfile struct {
	tlsConfig   *tls.Config
	authorities map[string]struct{}
	notBefore   time.Time
	notAfter    time.Time

	mu      sync.Mutex
	clients map[HTTPTransportPolicy]*http.Client
}

// mtlsAuthority accepts only exact DNS names or IP literals with an optional
// numeric port. Both configuration and requests use the same canonical key.
func mtlsAuthority(raw string) string {
	if raw == "" || strings.ContainsAny(raw, "/?#@%*\\") || strings.HasSuffix(raw, ":") {
		return ""
	}
	u, err := url.Parse("https://" + raw)
	if err != nil || u.Host != raw {
		return ""
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		if strings.HasPrefix(raw, "[") != ip.Is6() {
			return ""
		}
		host = ip.String()
	} else {
		if strings.HasPrefix(raw, "[") || len(host) > 253 {
			return ""
		}
		for label := range strings.SplitSeq(host, ".") {
			if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' ||
				strings.Trim(label, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-") != "" {
				return ""
			}
		}
		host = strings.ToLower(host)
	}
	port := u.Port()
	if port == "" {
		port = "443"
	} else if number, err := strconv.ParseUint(port, 10, 16); err != nil || number == 0 || strconv.FormatUint(number, 10) != port {
		return ""
	}
	return net.JoinHostPort(host, port)
}

func loadTailinMTLSProfile() (*channelMTLSProfile, error) {
	profile := &channelMTLSProfile{
		authorities: make(map[string]struct{}),
		clients:     make(map[HTTPTransportPolicy]*http.Client),
	}
	for entry := range strings.SplitSeq(os.Getenv("TAILIN_MTLS_ALLOWED_HOSTS"), ",") {
		authority := mtlsAuthority(strings.TrimSpace(entry))
		if authority == "" {
			return nil, errors.New("invalid or missing TAILIN_MTLS_ALLOWED_HOSTS")
		}
		profile.authorities[authority] = struct{}{}
	}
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
	transport := &channelMTLSTransport{
		profile: profile,
		origins: make(map[string]http.RoundTripper, len(profile.authorities)),
	}
	for authority := range profile.authorities {
		client := newHTTPClientFromTransportFactory(policy, func() *http.Transport {
			tr := newRelayHTTPTransport()
			tr.Proxy = nil
			tr.TLSClientConfig = profile.tlsConfig.Clone()
			return tr
		})
		transport.origins[authority] = client.Transport
	}
	client := newRelayHTTPClient(transport)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	profile.clients[policy] = client
	return client, nil
}

type channelMTLSTransport struct {
	profile *channelMTLSProfile
	origins map[string]http.RoundTripper
}

func (t *channelMTLSTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	origin, err := t.originForRequest(req)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return origin.RoundTrip(req)
}

func (t *channelMTLSTransport) originForRequest(req *http.Request) (http.RoundTripper, error) {
	if req.URL == nil || req.URL.Scheme != "https" || req.URL.Opaque != "" || req.URL.User != nil {
		return nil, errors.New("channel mTLS requires an HTTPS upstream URL without user information")
	}
	authority := mtlsAuthority(req.URL.Host)
	origin := t.origins[authority]
	if origin == nil || (req.Host != "" && req.Host != req.URL.Host && mtlsAuthority(req.Host) != authority) {
		return nil, errors.New("upstream authority is not allowed by the channel mTLS profile")
	}
	if proxyURL, err := http.ProxyFromEnvironment(req); err != nil || proxyURL != nil {
		return nil, errors.New("channel mTLS requires a direct connection; check NO_PROXY")
	}
	if now := time.Now(); now.Before(t.profile.notBefore) || !now.Before(t.profile.notAfter) {
		return nil, errors.New("Tailin mTLS client certificate is outside its validity period")
	}
	return origin, nil
}

func (t *channelMTLSTransport) CloseIdleConnections() {
	for _, origin := range t.origins {
		closeIdleConnections(origin)
	}
}
