package controller

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	channelrpm "github.com/QuantumNous/new-api/pkg/channel_rpm"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/claude"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func issueChannelTestCertificate(t *testing.T, template x509.Certificate, issuer *tls.Certificate) tls.Certificate {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	if template.NotBefore.IsZero() {
		template.NotBefore, template.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	}
	template.BasicConstraintsValid = true
	parent, signingKey := &template, privateKey
	if issuer != nil {
		parent, signingKey = issuer.Leaf, issuer.PrivateKey.(ed25519.PrivateKey)
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, parent, publicKey, signingKey)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: privateKey, Leaf: leaf}
}

func TestTailinChannelMTLS(t *testing.T) {
	// The deployment profile is loaded once per process. Isolate its keys, trust
	// store and client pools across other tests and repeated -count runs.
	const childEnv = "TEST_TAILIN_MTLS_CHILD"
	variant := os.Getenv(childEnv)
	if variant == "" {
		executable, err := os.Executable()
		require.NoError(t, err)
		for _, name := range []string{"valid", "expired", "mismatched-key"} {
			t.Run(name, func(t *testing.T) {
				cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestTailinChannelMTLS$")
				cmd.Env = append(os.Environ(), childEnv+"="+name)
				output, err := cmd.CombinedOutput()
				require.NoError(t, err, "%s", output)
			})
		}
		return
	}

	ca := issueChannelTestCertificate(t, x509.Certificate{
		Subject: pkix.Name{CommonName: "Channel test CA"}, IsCA: true, KeyUsage: x509.KeyUsageCertSign,
	}, nil)
	clientTemplate := x509.Certificate{
		Subject: pkix.Name{CommonName: "Test supplier"}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	if variant == "expired" {
		clientTemplate.NotBefore, clientTemplate.NotAfter = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
	}
	clientCert := issueChannelTestCertificate(t, clientTemplate, &ca)
	serverCert := issueChannelTestCertificate(t, x509.Certificate{
		DNSNames:    []string{"localhost"},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, &ca)
	pool := x509.NewCertPool()
	pool.AddCert(ca.Leaf)

	var forbiddenHandshakes atomic.Int32
	forbidden := httptest.NewUnstartedServer(http.NotFoundHandler())
	forbidden.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		forbiddenHandshakes.Add(1)
		return nil, nil
	}}
	forbidden.StartTLS()
	defer forbidden.Close()
	untrusted := httptest.NewTLSServer(http.NotFoundHandler())
	defer untrusted.Close()

	const modelName = "test-tailin-chat"
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, clientCert.Leaf.Raw, r.TLS.PeerCertificates[0].Raw)
		assert.Equal(t, "Bearer test-api-key", r.Header.Get("Authorization"))
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/chat/completions":
			var req struct{ Stream bool }
			if !assert.NoError(t, common.DecodeJson(r.Body, &req)) {
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			if req.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: "+`{"choices":[{"index":0,"delta":{"content":"stream via mTLS"}}]}`+"\n\n")
				w.(http.Flusher).Flush()
				_, _ = io.WriteString(w, "data: "+`{"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`+"\n\ndata: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"chat via mTLS"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
		case "GET /v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"test-tailin-chat"}]}`)
		case "GET /redirect/v1/models":
			http.Redirect(w, r, forbidden.URL+"/v1/models", http.StatusTemporaryRedirect)
		default:
			http.NotFound(w, r)
		}
	}))
	upstream.TLS = &tls.Config{Certificates: []tls.Certificate{serverCert}, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert}
	upstream.StartTLS()
	defer upstream.Close()

	// On the same origin a normal Gemini channel must never reuse the
	// authenticated connection of a channel that selected the certificate.
	gemini := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET /v1beta/models", r.Method+" "+r.URL.Path)
		assert.Equal(t, "test-gemini-key", r.Header.Get("x-goog-api-key"))
		response := `{"models":[{"name":"models/ordinary"}]}`
		if len(r.TLS.PeerCertificates) > 0 {
			assert.Equal(t, clientCert.Leaf.Raw, r.TLS.PeerCertificates[0].Raw)
			response = `{"models":[{"name":"models/authenticated"}]}`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, response)
	}))
	gemini.TLS = &tls.Config{Certificates: []tls.Certificate{serverCert}, ClientCAs: pool, ClientAuth: tls.VerifyClientCertIfGiven}
	gemini.StartTLS()
	defer gemini.Close()

	clientKey := clientCert.PrivateKey
	if variant == "mismatched-key" {
		clientKey = serverCert.PrivateKey
	}
	key, err := x509.MarshalPKCS8PrivateKey(clientKey)
	require.NoError(t, err)
	for name, block := range map[string]*pem.Block{
		"TAILIN_MTLS_CERT_FILE": {Type: "CERTIFICATE", Bytes: clientCert.Leaf.Raw},
		"TAILIN_MTLS_KEY_FILE":  {Type: "PRIVATE KEY", Bytes: key},
		"TAILIN_MTLS_CA_FILE":   {Type: "CERTIFICATE", Bytes: ca.Leaf.Raw},
	} {
		path := filepath.Join(t.TempDir(), name+".pem")
		require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(block), 0600))
		t.Setenv(name, path)
	}
	// Give ordinary channels the same server trust so their negative control
	// fails only when the upstream requests the missing client certificate.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool}
	http.DefaultTransport = transport
	service.InitHttpClient()
	// Requests must keep using the identity loaded at startup.
	t.Setenv("TAILIN_MTLS_KEY_FILE", filepath.Join(t.TempDir(), "missing.key"))

	ch := &model.Channel{Name: "tailin-test", Type: constant.ChannelTypeOpenAI, Key: "test-api-key", Status: common.ChannelStatusEnabled, Group: "default", Models: modelName, BaseURL: &upstream.URL}
	ch.SetSetting(dto.ChannelSettings{MTLSProfile: dto.MTLSProfileTailin})
	if variant != "valid" {
		_, err := fetchChannelUpstreamModelIDs(ch)
		if variant == "mismatched-key" {
			require.ErrorContains(t, err, "certificate and key")
		} else {
			require.ErrorContains(t, err, "outside its validity period")
		}
		ordinary := &model.Channel{Type: constant.ChannelTypeGemini, Key: "test-gemini-key", BaseURL: &gemini.URL}
		models, err := fetchChannelUpstreamModelIDs(ordinary)
		require.NoError(t, err)
		assert.Equal(t, []string{"ordinary"}, models)
		return
	}

	t.Run("Gemini certificate stays scoped to the selected channel", func(t *testing.T) {
		channel := &model.Channel{Type: constant.ChannelTypeGemini, Key: "test-gemini-key", BaseURL: &gemini.URL}
		for _, tc := range []struct{ profile, expected string }{
			{"", "ordinary"},
			{dto.MTLSProfileTailin, "authenticated"},
			{"", "ordinary"},
			{dto.MTLSProfileTailin, "authenticated"},
		} {
			channel.SetSetting(dto.ChannelSettings{MTLSProfile: tc.profile})
			models, err := fetchChannelUpstreamModelIDs(channel)
			require.NoError(t, err)
			assert.Equal(t, []string{tc.expected}, models)
		}
	})

	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Token{}, &model.ChannelMetric{}, &model.CasbinRule{}, &model.AuthzRole{}, &model.AuditLog{}))
	require.NoError(t, i18n.Init())
	common.LogConsumeEnabled, common.MemoryCacheEnabled, common.RetryTimes = false, false, 0
	constant.StreamingTimeout = 5
	operation_setting.GetQuotaSetting().EnableFreeModelPreConsume = false
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"test-tailin-chat":0}`))
	user := &model.User{Username: "tailin-test", Role: common.RoleAdminUser, Group: "default", Quota: 100000}
	require.NoError(t, db.Create(user).Error)
	setting := *ch.Setting
	ch.Setting = nil
	require.NoError(t, ch.Insert())
	t.Run("partial updates bind only supported channels", func(t *testing.T) {
		require.NoError(t, authz.Init(db))
		require.NoError(t, authz.SetUserPermissions(user.Id, authz.PermissionsMap{
			authz.ResourceChannel: {authz.ActionWrite: true, authz.ActionSensitiveWrite: true},
		}))
		c, w := newAuthenticatedContext(t, http.MethodPut, "/api/channel/", gin.H{"id": ch.Id, "setting": setting}, user.Id)
		c.Set("role", user.Role)
		UpdateChannel(c)
		response := decodeAPIResponse(t, w)
		require.True(t, response.Success, response.Message)

		c, w = newAuthenticatedContext(t, http.MethodPut, "/api/channel/", gin.H{"id": ch.Id, "type": constant.ChannelTypeOllama}, user.Id)
		c.Set("role", user.Role)
		UpdateChannel(c)
		response = decodeAPIResponse(t, w)
		require.False(t, response.Success)
		require.Contains(t, response.Message, "does not support outbound mTLS")
	})
	ch, err = model.GetChannelById(ch.Id, true)
	require.NoError(t, err)
	require.Equal(t, constant.ChannelTypeOpenAI, ch.Type)
	require.Equal(t, dto.MTLSProfileTailin, ch.GetSetting().MTLSProfile)

	for _, stream := range []bool{false, true} {
		t.Run("relay/stream="+strconv.FormatBool(stream), func(t *testing.T) {
			c, w := newAuthenticatedContext(t, http.MethodPost, "/v1/chat/completions", gin.H{
				"model": modelName, "messages": []gin.H{{"role": "user", "content": "hello"}}, "stream": stream,
			}, user.Id)
			common.SetContextKey(c, constant.ContextKeyUserGroup, user.Group)
			common.SetContextKey(c, constant.ContextKeyUsingGroup, user.Group)
			common.SetContextKey(c, constant.ContextKeyTokenGroup, user.Group)
			common.SetContextKey(c, constant.ContextKeyUserQuota, user.Quota)
			require.Nil(t, middleware.SetupContextForSelectedChannel(c, ch, modelName))
			Relay(c, types.RelayFormatOpenAI)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			if stream {
				assert.Contains(t, w.Header().Get("Content-Type"), "text/event-stream")
				assert.Contains(t, w.Body.String(), "stream via mTLS")
				assert.Contains(t, w.Body.String(), "data: [DONE]")
			} else {
				assert.Contains(t, w.Body.String(), "chat via mTLS")
			}
		})
	}
	t.Run("channel test", func(t *testing.T) {
		result := testChannel(t.Context(), ch, user.Id, modelName, "", false)
		require.NoError(t, result.localErr)
		require.Nil(t, result.newAPIError)
	})
	t.Run("saved and preview model lists", func(t *testing.T) {
		c, w := newAuthenticatedContext(t, http.MethodGet, "/api/channel/fetch_models/"+strconv.Itoa(ch.Id), nil, user.Id)
		c.AddParam("id", strconv.Itoa(ch.Id))
		FetchUpstreamModels(c)
		require.JSONEq(t, `{"success":true,"message":"","data":["test-tailin-chat"]}`, w.Body.String())
		c, w = newAuthenticatedContext(t, http.MethodPost, "/api/channel/fetch_models", gin.H{
			"type": ch.Type, "key": ch.Key, "base_url": upstream.URL, "mtls_profile": "tailin",
		}, user.Id)
		FetchModels(c)
		require.JSONEq(t, `{"success":true,"message":"","data":["test-tailin-chat"]}`, w.Body.String())
	})
	tailin := ch.GetSetting()
	t.Run("unsupported stored binding", func(t *testing.T) {
		unsupported := *ch
		unsupported.Type = constant.ChannelTypeOllama
		c, _ := newAuthenticatedContext(t, http.MethodPost, "/v1/chat/completions", nil, user.Id)
		require.NotNil(t, middleware.SetupContextForSelectedChannel(c, &unsupported, modelName))
		_, err := fetchChannelUpstreamModelIDs(&unsupported)
		require.ErrorContains(t, err, "does not support outbound mTLS")
	})
	for _, tc := range []struct {
		name, baseURL string
		setting       dto.ChannelSettings
		wantErr       string
	}{
		{"unbound channel", upstream.URL, dto.ChannelSettings{}, "certificate required"},
		{"untrusted server certificate", untrusted.URL, tailin, "x509:"},
		{"plain HTTP", "http://" + forbidden.Listener.Addr().String(), tailin, "requires an HTTPS upstream URL"},
		{"URL user info", "https://user@" + forbidden.Listener.Addr().String(), tailin, "without user information"},
		{"cross origin redirect", upstream.URL + "/redirect", tailin, "307"},
		{"explicit proxy", upstream.URL, dto.ChannelSettings{MTLSProfile: tailin.MTLSProfile, Proxy: forbidden.URL}, "direct connection"},
		{"disabled verification", untrusted.URL, dto.ChannelSettings{MTLSProfile: tailin.MTLSProfile, TLSInsecureSkipVerify: true}, "certificate verification"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := &model.Channel{Type: ch.Type, Key: ch.Key, BaseURL: &tc.baseURL}
			target.SetSetting(tc.setting)
			_, err := fetchChannelUpstreamModelIDs(target)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
	t.Run("account selects a different HTTPS host without reloading the certificate", func(t *testing.T) {
		_, port, err := net.SplitHostPort(upstream.Listener.Addr().String())
		require.NoError(t, err)
		account, err := common.Marshal(model.ChannelCredential{Key: ch.Key, BaseURL: "https://localhost:" + port})
		require.NoError(t, err)
		target := &model.Channel{Type: ch.Type, Key: string(account), ChannelInfo: model.ChannelInfo{AccountCredentials: true}, BaseURL: &forbidden.URL, Setting: ch.Setting}
		models, err := fetchChannelUpstreamModelIDs(target)
		require.NoError(t, err)
		assert.Equal(t, []string{modelName}, models)
	})
	t.Run("mismatched Host override", func(t *testing.T) {
		header, err := common.Marshal(map[string]string{"Host": forbidden.Listener.Addr().String()})
		require.NoError(t, err)
		target := &model.Channel{Type: ch.Type, Key: ch.Key, BaseURL: &upstream.URL, Setting: ch.Setting, HeaderOverride: common.GetPointer(string(header))}
		_, err = fetchChannelUpstreamModelIDs(target)
		require.ErrorContains(t, err, "Host")
	})
	t.Run("realtime WebSocket", func(t *testing.T) {
		c, _ := newAuthenticatedContext(t, http.MethodGet, "/v1/realtime", nil, user.Id)
		info := &relaycommon.RelayInfo{
			RelayMode: relayconstant.RelayModeRealtime, RequestURLPath: "/v1/realtime",
			ChannelMeta: &relaycommon.ChannelMeta{ChannelType: ch.Type, ChannelBaseUrl: forbidden.URL, ChannelSetting: tailin},
		}
		_, err := (&openai.Adaptor{}).DoRequest(c, info, nil)
		require.ErrorContains(t, err, "do not support WebSockets")
	})
	assert.Zero(t, forbiddenHandshakes.Load(), "no TLS handshakes may reach an unintended destination")
}

func TestRelayKeepAliveDuringImagePreparation(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled, previousInterval := settings.PingIntervalEnabled, settings.PingIntervalSeconds
	previousCount, previousMedia := constant.CountToken, constant.GetMediaToken
	fetchSettings := system_setting.GetFetchSetting()
	previousFetchSettings := *fetchSettings
	fetchSettings.AllowPrivateIp = true
	fetchSettings.AllowedPorts = []string{"1-65535"}
	settings.PingIntervalEnabled, settings.PingIntervalSeconds = true, 1
	constant.CountToken, constant.GetMediaToken = true, true
	t.Cleanup(func() {
		settings.PingIntervalEnabled, settings.PingIntervalSeconds = previousEnabled, previousInterval
		constant.CountToken, constant.GetMediaToken = previousCount, previousMedia
		*fetchSettings = previousFetchSettings
	})
	service.InitHttpClient()

	imageRequested := make(chan struct{})
	releaseImage := make(chan struct{})
	var releaseOnce sync.Once
	imageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(imageRequested)
		<-releaseImage
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer imageServer.Close()
	engine := gin.New()
	engine.POST("/v1/messages", func(c *gin.Context) {
		common.SetContextKey(c, constant.ContextKeyOriginalModel, "claude-sonnet-4-20250514")
		Relay(c, types.RelayFormatClaude)
	})
	gateway := httptest.NewServer(engine)
	defer gateway.Close()
	defer releaseOnce.Do(func() { close(releaseImage) })

	body := `{"model":"claude-sonnet-4-20250514","max_tokens":16,"stream":true,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"` + imageServer.URL + `"}}]}]}`
	client := &http.Client{Timeout: 4 * time.Second}
	response, err := client.Post(gateway.URL+"/v1/messages", "application/json", strings.NewReader(body))
	require.NoError(t, err, "the gateway must send keepalive while its image download is blocked")
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "text/event-stream", response.Header.Get("Content-Type"))
	reader := bufio.NewReader(response.Body)
	for range 2 {
		line, readErr := reader.ReadString('\n')
		require.NoError(t, readErr)
		require.Equal(t, ": PING\n", line)
		line, readErr = reader.ReadString('\n')
		require.NoError(t, readErr)
		require.Equal(t, "\n", line)
	}
	select {
	case <-imageRequested:
	default:
		t.Fatal("the request never reached image preparation")
	}
	releaseOnce.Do(func() { close(releaseImage) })
	remaining, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Contains(t, string(remaining), "event: error\n")
	require.Contains(t, string(remaining), `"type":"error"`)
	require.Contains(t, string(remaining), "data: ")
}

func TestRelayKeepAliveAcrossUpstreamRetries(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled, previousInterval := settings.PingIntervalEnabled, settings.PingIntervalSeconds
	settings.PingIntervalEnabled, settings.PingIntervalSeconds = true, 1
	t.Cleanup(func() {
		settings.PingIntervalEnabled, settings.PingIntervalSeconds = previousEnabled, previousInterval
	})
	service.InitHttpClient()
	var attempts atomic.Int32
	retryStarted, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		close(retryStarted)
		select {
		case <-release:
			_, _ = io.WriteString(w, "data: ok\n\n")
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	engine := gin.New()
	engine.POST("/v1/messages", func(c *gin.Context) {
		stop := helper.StartStreamKeepAlive(c, 10*time.Millisecond)
		defer stop()
		if !assert.NoError(t, http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(5*time.Second))) {
			return
		}
		info := &relaycommon.RelayInfo{IsStream: true, ChannelMeta: &relaycommon.ChannelMeta{}}
		for range 2 {
			request, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, upstream.URL, strings.NewReader("{}"))
			if !assert.NoError(t, err) {
				return
			}
			response, err := channel.DoRequest(c, request, info)
			if !assert.NoError(t, err) {
				return
			}
			if response.StatusCode == http.StatusTooManyRequests {
				response.Body.Close()
				continue
			}
			_, _ = io.Copy(c.Writer, response.Body)
			response.Body.Close()
		}
	})
	gateway := httptest.NewServer(engine)
	defer gateway.Close()
	defer releaseOnce.Do(func() { close(release) })
	client := &http.Client{Timeout: 4 * time.Second}
	response, err := client.Post(gateway.URL+"/v1/messages", "application/json", strings.NewReader("{}"))
	require.NoError(t, err)
	defer response.Body.Close()
	select {
	case <-retryStarted:
	case <-time.After(time.Second):
		t.Fatal("the upstream retry did not start")
	}
	reader := bufio.NewReader(response.Body)
	for range 2 {
		line, readErr := reader.ReadString('\n')
		require.NoError(t, readErr)
		require.Equal(t, ": PING\n", line)
		line, readErr = reader.ReadString('\n')
		require.NoError(t, readErr)
		require.Equal(t, "\n", line)
	}
	releaseOnce.Do(func() { close(release) })
	body, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Contains(t, string(body), "data: ok\n\n")
	require.Equal(t, int32(2), attempts.Load())
}

func TestRelayKeepAlivePreservesValidationErrors(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled := settings.PingIntervalEnabled
	settings.PingIntervalEnabled = true
	t.Cleanup(func() { settings.PingIntervalEnabled = previousEnabled })
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-20250514","stream":true}`))
	c.Request.Header.Set("Content-Type", "application/json")
	Relay(c, types.RelayFormatClaude)
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Contains(t, recorder.Header().Get("Content-Type"), "application/json")
	require.NotContains(t, recorder.Body.String(), ": PING")
}

func TestStreamKeepAlivePreservesFastHTTPFailures(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled, previousInterval := settings.PingIntervalEnabled, settings.PingIntervalSeconds
	settings.PingIntervalEnabled, settings.PingIntervalSeconds = true, 60
	t.Cleanup(func() {
		settings.PingIntervalEnabled, settings.PingIntervalSeconds = previousEnabled, previousInterval
	})
	service.InitHttpClient()
	for _, status := range []int{http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":"request rejected"}`)
			}))
			defer upstream.Close()
			engine := gin.New()
			engine.POST("/v1/messages", func(c *gin.Context) {
				stop := helper.StartStreamKeepAlive(c, time.Minute)
				defer stop()
				request, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, upstream.URL, strings.NewReader("{}"))
				if !assert.NoError(t, err) {
					return
				}
				info := &relaycommon.RelayInfo{IsStream: true, ChannelMeta: &relaycommon.ChannelMeta{}}
				response, err := channel.DoRequest(c, request, info)
				if !assert.NoError(t, err) {
					return
				}
				defer response.Body.Close()
				body, err := io.ReadAll(response.Body)
				if assert.NoError(t, err) {
					c.Header("Content-Type", "application/json")
					c.Data(response.StatusCode, "application/json", body)
				}
			})
			gateway := httptest.NewServer(engine)
			defer gateway.Close()
			client := &http.Client{Timeout: 4 * time.Second}
			response, err := client.Post(gateway.URL+"/v1/messages", "application/json", strings.NewReader("{}"))
			require.NoError(t, err)
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Equal(t, status, response.StatusCode)
			require.Equal(t, "application/json", response.Header.Get("Content-Type"))
			require.JSONEq(t, `{"error":"request rejected"}`, string(body))
		})
	}
}

func TestRelayKeepAliveHonorsStreamSettings(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled := settings.PingIntervalEnabled
	previousCount, previousMedia, previousNonStreamMedia := constant.CountToken, constant.GetMediaToken, constant.GetMediaTokenNotStream
	constant.CountToken, constant.GetMediaToken, constant.GetMediaTokenNotStream = true, true, true
	t.Cleanup(func() {
		settings.PingIntervalEnabled = previousEnabled
		constant.CountToken, constant.GetMediaToken, constant.GetMediaTokenNotStream = previousCount, previousMedia, previousNonStreamMedia
	})
	for _, test := range []struct {
		name    string
		enabled bool
		stream  bool
	}{
		{name: "ping disabled", enabled: false, stream: true},
		{name: "non-streaming", enabled: true, stream: false},
		{name: "fast streaming failure", enabled: true, stream: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			settings.PingIntervalEnabled = test.enabled
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			body := `{"model":"claude-sonnet-4-20250514","max_tokens":16,"stream":` + strconv.FormatBool(test.stream) + `,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"!"}}]}]}`
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "claude-sonnet-4-20250514")
			Relay(c, types.RelayFormatClaude)
			require.Equal(t, http.StatusInternalServerError, recorder.Code)
			require.Contains(t, recorder.Header().Get("Content-Type"), "application/json")
			require.NotContains(t, recorder.Body.String(), ": PING")
			var response map[string]any
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			require.Equal(t, "error", response["type"])
		})
	}
}

func TestRelayStreamErrorAfterKeepAlive(t *testing.T) {
	for _, format := range []types.RelayFormat{types.RelayFormatClaude, types.RelayFormatOpenAI} {
		t.Run(string(format), func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/stream", nil)
			helper.SetEventStreamHeaders(c)
			require.NoError(t, helper.PingData(c))
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://provider.example")
			common.SetContextKey(c, constant.ContextKeyUpstreamRequestOrigin, "https://provider.example")
			apiError := types.NewErrorWithStatusCode(errors.New("upstream rejected input at https://provider.example/v1/messages"), types.ErrorCodeBadResponseStatusCode, http.StatusBadRequest)
			writeRelayStreamError(c, format, apiError)
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Equal(t, "text/event-stream", recorder.Header().Get("Content-Type"))
			require.Contains(t, recorder.Body.String(), "upstream rejected input")
			require.NotContains(t, recorder.Body.String(), "provider.example")
			status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
			require.True(t, ok)
			require.True(t, status.ResponseFailed(), "stream errors must not consume the successful-request rate limit")
			require.Equal(t, http.StatusBadRequest, status.OutcomeSnapshot().ErrorStatus)
			if format == types.RelayFormatClaude {
				require.Contains(t, recorder.Body.String(), "event: error\n")
			} else {
				require.Contains(t, recorder.Body.String(), "data: [DONE]")
			}
		})
	}
}

func TestStreamKeepAliveCancellation(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	requestContext, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.Request = httptest.NewRequest(http.MethodPost, "/stream", nil).WithContext(requestContext)
	stop := helper.StartStreamKeepAlive(c, time.Hour)
	cancel()
	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("keepalive did not stop after client cancellation")
	}
	_, err := c.Writer.WriteString("data: done\n\n")
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(recorder.Body.String(), "data: done\n\n"))
}

func TestClaudeStreamRetryBoundary(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previousTimeout, previousTTFT := constant.StreamingTimeout, constant.TTFTTimeoutSeconds
	settings := operation_setting.GetGeneralSetting()
	previousPing := settings.PingIntervalEnabled
	previousRetry := operation_setting.AutomaticRetryStatusCodeRanges
	constant.StreamingTimeout, constant.TTFTTimeoutSeconds = 30, 0
	settings.PingIntervalEnabled = false
	operation_setting.AutomaticRetryStatusCodeRanges = []operation_setting.StatusCodeRange{{Start: 500, End: 503}}
	t.Cleanup(func() {
		constant.StreamingTimeout, constant.TTFTTimeoutSeconds = previousTimeout, previousTTFT
		settings.PingIntervalEnabled = previousPing
		operation_setting.AutomaticRetryStatusCodeRanges = previousRetry
	})
	const start = "event: message_start\ndata: " + `{"type":"message_start","message":{"id":"msg_A","type":"message","role":"assistant","model":"claude-test","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n"
	const ping = "event: ping\ndata: {\"type\":\"ping\"}\n\n"
	const partial = "event: content_block_start\ndata: " + `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\nevent: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}` + "\n\n"
	const failure = "event: error\ndata: " + `{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low"},"provider_meta":{"trace_id":"trace_A"}}` + "\n\n"
	const completion = "event: message_delta\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}` + "\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	for _, tc := range []struct {
		name, prefix                                  string
		commentPing, convertedStart, malformed, retry bool
	}{
		{name: "error before message stays internal", retry: true},
		{name: "keepalive does not prevent retry", commentPing: true, retry: true},
		{name: "upstream ping does not prevent retry", prefix: ping, retry: true},
		{name: "native message start prevents retry", prefix: start},
		{name: "converted message start prevents retry", convertedStart: true},
		{name: "partial content prevents retry", prefix: start + partial},
		{name: "malformed chunk after message prevents retry", prefix: start, malformed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatClaude, IsStream: true, StartTime: time.Now(), ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "claude-test"}}
			if tc.commentPing {
				helper.SetEventStreamHeaders(c)
				require.NoError(t, helper.PingData(c))
			}
			if tc.convertedStart {
				helper.SetEventStreamHeaders(c)
				require.NoError(t, openai.HandleStreamFormat(c, info, `{"id":"chatcmpl_A","object":"chat.completion.chunk","model":"test-model","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`, false, false))
			}
			failureData := failure
			if tc.malformed {
				failureData = "data: {broken JSON\n\n"
			}
			upstream := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(tc.prefix + failureData))}
			_, apiErr := claude.ClaudeStreamHandler(c, upstream, info)
			require.NotNil(t, apiErr)
			// Attempt state can be reset; the downstream response remains committed.
			info.StreamStatus = nil
			require.Equal(t, tc.retry, service.ShouldRetryRelayError(c, apiErr, 1))
			if tc.retry {
				require.NotContains(t, recorder.Body.String(), "event: error\n")
				success := &http.Response{StatusCode: http.StatusOK, Header: upstream.Header, Body: io.NopCloser(strings.NewReader(strings.ReplaceAll(start, "msg_A", "msg_B") + completion))}
				_, retryErr := claude.ClaudeStreamHandler(c, success, info)
				require.Nil(t, retryErr)
				assert.NotContains(t, recorder.Body.String(), "event: error\n")
				assert.Contains(t, recorder.Body.String(), "event: message_stop\n")
			} else {
				channelErr := types.NewError(errors.New("no available channel key"), types.ErrorCodeChannelNoAvailableKey)
				assert.False(t, service.ShouldRetryRelayError(c, channelErr, 1), "channel errors must not restart an open message")
				writeRelayStreamError(c, types.RelayFormatClaude, apiErr)
				writeRelayStreamError(c, types.RelayFormatClaude, apiErr)
				assert.Equal(t, 1, strings.Count(recorder.Body.String(), "event: error\n"))
				if !tc.malformed {
					assert.Contains(t, recorder.Body.String(), `"provider_meta":{"trace_id":"trace_A"}`)
				}
				assert.NotContains(t, recorder.Body.String(), "event: message_stop\n")
				assert.NotContains(t, recorder.Body.String(), "msg_B")
			}
			assert.Equal(t, 1, strings.Count(recorder.Body.String(), "event: message_start\n"))
		})
	}
}

func TestClaudeMessageStartBlocksConfiguredGroupFallback(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	previousDB := model.DB
	previousRedis, previousMemory := common.RedisEnabled, common.MemoryCacheEnabled
	model.DB, common.RedisEnabled, common.MemoryCacheEnabled = db, false, false
	t.Cleanup(func() {
		model.DB, common.RedisEnabled, common.MemoryCacheEnabled = previousDB, previousRedis, previousMemory
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.GroupChannelFallback{}))
	fallback := &model.Channel{Id: 2, Name: "fallback", Type: constant.ChannelTypeAnthropic, Status: common.ChannelStatusEnabled, Key: "test-only"}
	require.NoError(t, db.Create(fallback).Error)
	require.NoError(t, db.Create(&model.GroupChannelFallback{GroupName: "stream-test", ChannelType: fallback.Type, FallbackChannelId: fallback.Id, Enabled: true}).Error)
	selected, err := service.ResolveGroupFallbackChannel("stream-test", fallback.Type)
	require.NoError(t, err)
	require.NotNil(t, selected)
	require.Equal(t, fallback.Id, selected.Id, "the fallback is available before the response starts")
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	require.NoError(t, helper.ClaudeData(c, dto.ClaudeResponse{Type: "message_start"}))
	info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatClaude, OriginModelName: "claude-test"}
	retry := &service.RetryParam{Ctx: c, TokenGroup: "stream-test", Retry: common.GetPointer(0)}
	last := &model.Channel{Id: 1, Type: fallback.Type}
	handled, apiErr := tryGroupFallbackAfterRetryExhausted(c, info, types.RelayFormatClaude, retry, last)
	assert.False(t, handled, "even an available fallback must not restart a message already sent")
	assert.Nil(t, apiErr)
	assert.Empty(t, c.GetStringSlice("use_channel"))
}

func TestClaudeStreamFinalErrorAfterKeepAlive(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	helper.SetEventStreamHeaders(c)
	require.NoError(t, helper.PingData(c))
	info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatClaude, StreamStatus: relaycommon.NewStreamStatus()}
	state := &claude.ClaudeResponseInfo{Usage: &dto.Usage{}}
	failure := `{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low"}}`
	apiErr := claude.HandleStreamResponseData(c, info, state, failure)
	require.NotNil(t, apiErr)
	require.NotContains(t, recorder.Body.String(), "event: error\n")
	require.False(t, service.ShouldRetryRelayError(c, apiErr, 0))
	writeRelayStreamError(c, types.RelayFormatClaude, apiErr)
	writeRelayStreamError(c, types.RelayFormatClaude, apiErr)
	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "text/event-stream", recorder.Header().Get("Content-Type"))
	assert.Equal(t, 1, strings.Count(recorder.Body.String(), "event: error\n"))
	assert.Contains(t, recorder.Body.String(), `"type":"invalid_request_error"`)
	assert.Contains(t, recorder.Body.String(), "Your credit balance is too low")
	assert.NotContains(t, recorder.Body.String(), "event: message_start\n")
	assert.NotContains(t, recorder.Body.String(), "event: message_stop\n")
}

func TestClaudeRetryBoundaryPreservesOtherFormats(t *testing.T) {
	previousRetry := operation_setting.AutomaticRetryStatusCodeRanges
	operation_setting.AutomaticRetryStatusCodeRanges = []operation_setting.StatusCodeRange{{Start: 500, End: 503}}
	t.Cleanup(func() { operation_setting.AutomaticRetryStatusCodeRanges = previousRetry })
	for _, format := range []types.RelayFormat{types.RelayFormatOpenAI, types.RelayFormatGemini} {
		t.Run(string(format), func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			info := &relaycommon.RelayInfo{RelayFormat: format, StreamStatus: relaycommon.NewStreamStatus(), ChannelMeta: &relaycommon.ChannelMeta{}}
			state := &claude.ClaudeResponseInfo{Usage: &dto.Usage{}}
			for _, data := range []string{
				`{"type":"message_start","message":{"id":"msg_A","type":"message","role":"assistant","model":"claude-test","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`,
			} {
				require.Nil(t, claude.HandleStreamResponseData(c, info, state, data))
			}
			require.Contains(t, recorder.Body.String(), "hello")
			apiErr := claude.HandleStreamResponseData(c, info, state, `{"type":"error","error":{"type":"api_error","message":"upstream failed"}}`)
			require.NotNil(t, apiErr)
			assert.True(t, service.ShouldRetryRelayError(c, apiErr, 1), "the Claude-specific guard must preserve other response formats' existing retry policy")
			assert.NotContains(t, recorder.Body.String(), "event: message_start\n")
		})
	}
}

type partialClaudeWriteFailure struct {
	gin.ResponseWriter
}

func (w *partialClaudeWriteFailure) Write(data []byte) (int, error) {
	n, _ := w.ResponseWriter.Write(data[:min(1, len(data))])
	return n, io.ErrClosedPipe
}

func (w *partialClaudeWriteFailure) WriteString(data string) (int, error) {
	return w.Write([]byte(data))
}

func TestClaudeStreamInterruptedDownstream(t *testing.T) {
	for _, mode := range []string{"canceled before start", "canceled after start", "partial write failure"} {
		t.Run(mode, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)
			if mode == "canceled before start" {
				cancel()
			} else if mode == "partial write failure" {
				c.Writer = &partialClaudeWriteFailure{ResponseWriter: c.Writer}
			}
			require.NoError(t, helper.ClaudeData(c, dto.ClaudeResponse{Type: "message_start"}))
			if mode == "canceled before start" {
				assert.Empty(t, recorder.Body.String())
				return
			}
			apiErr := types.NewError(errors.New("upstream failed"), types.ErrorCodeChannelNoAvailableKey)
			assert.False(t, service.ShouldRetryRelayError(c, apiErr, 1), "a partial or interrupted write must never restart the downstream message")
			if mode == "canceled after start" {
				cancel()
				before := recorder.Body.String()
				writeRelayStreamError(c, types.RelayFormatClaude, apiErr)
				assert.Equal(t, before, recorder.Body.String(), "do not write after cancellation")
			} else {
				assert.NotEmpty(t, recorder.Body.String(), "the write delivered part of an event before failing")
				assert.NotContains(t, recorder.Body.String(), "message_start")
			}
		})
	}
}

func TestRelayChannelRPMRoutesWithoutConsumingRetry(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(strconv.FormatBool(cached), func(t *testing.T) {
			previousDB, previousLog := model.DB, model.LOG_DB
			previousRedis, previousCache, previousRetry, previousLogConsume := common.RedisEnabled, common.MemoryCacheEnabled, common.RetryTimes, common.LogConsumeEnabled
			previousRatios := ratio_setting.ModelRatio2JSONString()
			previousFree := operation_setting.GetQuotaSetting().EnableFreeModelPreConsume
			operation_setting.GetQuotaSetting().EnableFreeModelPreConsume = false
			t.Cleanup(func() { operation_setting.GetQuotaSetting().EnableFreeModelPreConsume = previousFree })
			t.Cleanup(func() {
				model.DB, model.LOG_DB = previousDB, previousLog
				common.RedisEnabled, common.MemoryCacheEnabled, common.RetryTimes, common.LogConsumeEnabled = previousRedis, previousCache, previousRetry, previousLogConsume
				require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(previousRatios))
			})
			db := setupModelListControllerTestDB(t)
			require.NoError(t, i18n.Init())
			require.NoError(t, db.AutoMigrate(&model.ChannelMetric{}, &model.Token{}))
			common.RedisEnabled, common.MemoryCacheEnabled, common.RetryTimes, common.LogConsumeEnabled = false, cached, 0, false
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"rpm-route":0}`))
			require.NoError(t, db.Create(&model.User{Id: 71, Username: "rpm-user", Group: "default", Quota: 1000000}).Error)
			service.InitHttpClient()
			var sent atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sent.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"chatcmpl-test","object":"chat.completion","model":"mapped-rpm","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
			}))
			defer upstream.Close()
			setting := `{"rpm":{"total":1,"models":{"mapped-rpm":1}}}`
			mapping := `{"rpm-route":"mapped-rpm"}`
			first := model.Channel{Id: int(time.Now().UnixNano()), Name: "full", Type: 1, Key: "test", Status: 1, Group: "default", Models: "rpm-route", BaseURL: &upstream.URL, Setting: &setting, ModelMapping: &mapping, Priority: common.GetPointer(int64(10))}
			second := first
			second.Id++
			second.Name = "available"
			second.Priority = common.GetPointer(int64(5))
			require.NoError(t, first.Insert())
			require.NoError(t, second.Insert())
			if cached {
				model.InitChannelCache()
			}
			decision, err := channelrpm.Try(context.Background(), first.Id, "mapped-rpm", first.GetSetting().RPM, "seed")
			require.NoError(t, err)
			require.True(t, decision.Allowed)
			request := func() (*httptest.ResponseRecorder, *gin.Context) {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"rpm-route","messages":[{"role":"user","content":"hello"}]}`))
				c.Request.Header.Set("Content-Type", "application/json")
				common.SetContextKey(c, constant.ContextKeyOriginalModel, "rpm-route")
				common.SetContextKey(c, constant.ContextKeyUserId, 71)
				common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
				common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
				common.SetContextKey(c, constant.ContextKeyTokenGroup, "default")
				common.SetContextKey(c, constant.ContextKeyUserQuota, 1000000)
				require.Nil(t, middleware.SetupContextForSelectedChannel(c, &first, "rpm-route"))
				Relay(c, types.RelayFormatOpenAI)
				return w, c
			}
			response, c := request()
			require.Equal(t, 200, response.Code, response.Body.String())
			assert.Equal(t, int32(1), sent.Load())
			assert.Equal(t, 1, service.RequestPolicy(c).Attempts)
			assert.Empty(t, response.Header().Get("Retry-After"))
			response, c = request()
			assert.Equal(t, 429, response.Code, response.Body.String())
			assert.Equal(t, int32(1), sent.Load(), "all-full requests must never reach upstream")
			assert.Equal(t, 0, service.RequestPolicy(c).Attempts)
			assert.NotEmpty(t, response.Header().Get("Retry-After"))
			require.NoError(t, perfmetrics.FlushChannelMetrics())
			var metrics []model.ChannelMetric
			require.NoError(t, db.Where("channel_id IN ?", []int{first.Id, second.Id}).Find(&metrics).Error)
			require.Len(t, metrics, 1)
			assert.Equal(t, second.Id, metrics[0].ChannelID)
			assert.Equal(t, "success", metrics[0].Result)
			assert.Equal(t, int64(1), metrics[0].Count)
		})
	}
}
