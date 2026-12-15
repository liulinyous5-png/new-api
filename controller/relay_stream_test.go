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
	"github.com/QuantumNous/new-api/relay/channel"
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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	// store and upstream ports across other tests and repeated -count runs.
	const childEnv = "TEST_TAILIN_MTLS_CHILD"
	variant := os.Getenv(childEnv)
	if variant == "" {
		executable, err := os.Executable()
		require.NoError(t, err)
		for _, name := range []string{
			"valid", "expired", "mismatched-key", "data-volume", "project-root",
			"custom-hosts", "invalid-hosts", "invalid-dotenv", "incomplete-pair", "no-identity",
		} {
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
	const defaultHost = "tailin2-maas-770k.applehelium.shop"
	serverCert := issueChannelTestCertificate(t, x509.Certificate{
		DNSNames:    []string{defaultHost},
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
	t.Setenv("TAILIN_MTLS_ALLOWED_HOSTS", strings.Join([]string{
		upstream.Listener.Addr().String(), untrusted.Listener.Addr().String(), gemini.Listener.Addr().String(),
	}, ","))
	// Give ordinary channels the same server trust so their negative control
	// fails only when the upstream requests the missing client certificate.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool}
	http.DefaultTransport = transport
	switch variant {
	case "data-volume", "project-root", "custom-hosts", "invalid-hosts", "invalid-dotenv", "incomplete-pair", "no-identity":
		t.Chdir(t.TempDir())
		dir := "tailin"
		if variant == "project-root" {
			dir = filepath.Join("data", dir)
		}
		require.NoError(t, os.MkdirAll(dir, 0700))
		require.NoError(t, os.Rename(os.Getenv("TAILIN_MTLS_CERT_FILE"), filepath.Join(dir, "client.crt")))
		if variant == "incomplete-pair" {
			// Never combine a partial mount with a key from the other directory.
			dir = filepath.Join("data", "tailin")
			require.NoError(t, os.MkdirAll(dir, 0700))
		}
		require.NoError(t, os.Rename(os.Getenv("TAILIN_MTLS_KEY_FILE"), filepath.Join(dir, "client.key")))
		for _, name := range []string{"TAILIN_MTLS_CERT_FILE", "TAILIN_MTLS_KEY_FILE", "TAILIN_MTLS_ALLOWED_HOSTS"} {
			require.NoError(t, os.Unsetenv(name))
		}
		switch variant {
		case "custom-hosts":
			t.Setenv("TAILIN_MTLS_ALLOWED_HOSTS", upstream.Listener.Addr().String())
		case "invalid-hosts":
			t.Setenv("TAILIN_MTLS_ALLOWED_HOSTS", "https://"+defaultHost+"/")
		case "invalid-dotenv":
			require.NoError(t, os.WriteFile(".env", []byte("TAILIN_MTLS_ALLOWED_HOSTS=custom.example\nBAD='unterminated"), 0600))
		case "no-identity":
			require.NoError(t, os.Rename("tailin", "unrelated"))
			require.NoError(t, os.Unsetenv("TAILIN_MTLS_CA_FILE"))
		}
		// Resolve only the expected authority to this test's mTLS server. The
		// test CA is the only Tailin setting required by this private issuer.
		t.Setenv("NO_PROXY", "*")
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != defaultHost+":443" && addr != upstream.Listener.Addr().String() {
				return nil, errors.New("unexpected dial target")
			}
			return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
		}
		service.InitHttpClient()
		baseURL := "https://" + defaultHost
		target := &model.Channel{Type: constant.ChannelTypeOpenAI, Key: "test-api-key", BaseURL: &baseURL}
		target.SetSetting(dto.ChannelSettings{MTLSProfile: dto.MTLSProfileTailin})
		models, err := fetchChannelUpstreamModelIDs(target)
		switch variant {
		case "custom-hosts":
			require.ErrorContains(t, err, "not allowed")
			target.BaseURL = &upstream.URL
			models, err = fetchChannelUpstreamModelIDs(target)
			require.NoError(t, err)
			assert.Equal(t, []string{modelName}, models)
		case "invalid-hosts":
			require.ErrorContains(t, err, "TAILIN_MTLS_ALLOWED_HOSTS")
		case "invalid-dotenv":
			require.ErrorContains(t, err, ".env could not be loaded")
			assert.NotContains(t, err.Error(), "unterminated")
		case "no-identity":
			require.ErrorContains(t, err, "client.crt and client.key")
		case "incomplete-pair":
			require.ErrorContains(t, err, "certificate and key")
		default:
			require.NoError(t, err)
			assert.Equal(t, []string{modelName}, models)
			for _, disallowed := range []string{baseURL + ":8443", "https://other." + defaultHost} {
				target.BaseURL = &disallowed
				_, err = fetchChannelUpstreamModelIDs(target)
				require.ErrorContains(t, err, "not allowed")
			}
		}
		return
	}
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
	require.NoError(t, db.AutoMigrate(&model.Token{}, &model.CasbinRule{}, &model.AuthzRole{}, &model.AuditLog{}))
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
	require.NoError(t, authz.Init(db))
	require.NoError(t, authz.SetUserPermissions(user.Id, authz.PermissionsMap{
		authz.ResourceChannel: {authz.ActionWrite: true, authz.ActionSensitiveWrite: true},
	}))
	t.Run("partial updates bind only supported channels", func(t *testing.T) {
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
	t.Run("binding a certificate preserves scheduled quality checks", func(t *testing.T) {
		require.NoError(t, db.AutoMigrate(&model.ChannelQualitySuite{}, &model.ChannelQualitySuiteItem{}))
		suite := &model.ChannelQualitySuite{Name: "scheduled"}
		require.NoError(t, db.Create(suite).Error)
		require.NoError(t, db.Create(&model.ChannelQualitySuiteItem{SuiteId: suite.Id, ProbeId: 1, Model: modelName}).Error)
		scheduled := &model.Channel{
			Name: "scheduled", Type: constant.ChannelTypeAnthropic, Key: "test-key", Models: modelName, Group: "default",
			QualityAutoEnabled: true, QualitySuiteId: suite.Id,
		}
		require.NoError(t, scheduled.Insert())
		c, w := newAuthenticatedContext(t, http.MethodPut, "/api/channel/", gin.H{"id": scheduled.Id, "setting": setting}, user.Id)
		c.Set("role", user.Role)
		UpdateChannel(c)
		response := decodeAPIResponse(t, w)
		require.True(t, response.Success, response.Message)
		saved, err := model.GetChannelById(scheduled.Id, true)
		require.NoError(t, err)
		assert.Equal(t, dto.MTLSProfileTailin, saved.GetSetting().MTLSProfile)
		assert.True(t, saved.QualityAutoEnabled)
		assert.Equal(t, suite.Id, saved.QualitySuiteId)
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
		{"unlisted origin", forbidden.URL, tailin, "not allowed"},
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
	t.Run("account endpoint and Host overrides", func(t *testing.T) {
		account, err := common.Marshal(model.ChannelCredential{Key: ch.Key, BaseURL: forbidden.URL})
		require.NoError(t, err)
		target := &model.Channel{Type: ch.Type, Key: string(account), ChannelInfo: model.ChannelInfo{AccountCredentials: true}, BaseURL: &upstream.URL, Setting: ch.Setting}
		_, err = fetchChannelUpstreamModelIDs(target)
		require.ErrorContains(t, err, "not allowed")

		header, err := common.Marshal(map[string]string{"Host": forbidden.Listener.Addr().String()})
		require.NoError(t, err)
		target = &model.Channel{Type: ch.Type, Key: ch.Key, BaseURL: &upstream.URL, Setting: ch.Setting, HeaderOverride: common.GetPointer(string(header))}
		_, err = fetchChannelUpstreamModelIDs(target)
		require.ErrorContains(t, err, "not allowed")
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
	assert.Zero(t, forbiddenHandshakes.Load(), "no TLS handshakes may reach the unlisted origin")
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
