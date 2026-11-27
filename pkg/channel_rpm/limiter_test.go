package channelrpm_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	hostdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	channelrpm "github.com/QuantumNous/new-api/pkg/channel_rpm"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/xunfei"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRollingAdmission(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			now := time.Unix(1700000000, 0)
			store := channelrpm.NewMemoryStore()
			previousEnabled, previousClient := common.RedisEnabled, common.RDB
			common.RedisEnabled = backend == "redis"
			t.Cleanup(func() { common.RedisEnabled, common.RDB = previousEnabled, previousClient })
			var server *miniredis.Miniredis
			if common.RedisEnabled {
				server = miniredis.RunT(t)
				common.RDB = redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
				t.Cleanup(func() { require.NoError(t, common.RDB.Close()) })
			}
			limits := &dto.ChannelRPMLimits{Total: 3, Models: map[string]int{"A": 1, "B": 2}}
			admit := func(model, id string) channelrpm.Decision {
				if server == nil {
					return store.Try(42, model, limits, id, now.UnixMilli())
				}
				server.SetTime(now)
				decision, err := channelrpm.Try(context.Background(), 42, model, limits, id)
				require.NoError(t, err)
				return decision
			}
			status := func() channelrpm.Status {
				if server == nil {
					return store.Status(42, limits, true, now.UnixMilli())
				}
				server.SetTime(now)
				statuses, err := channelrpm.ReadStatuses(context.Background(), map[int]*dto.ChannelRPMLimits{42: limits}, true)
				require.NoError(t, err)
				require.Len(t, statuses, 1)
				return statuses[0]
			}
			assert.True(t, admit("A", "first").Allowed)
			assert.True(t, admit("A", "first").Allowed, "an ambiguous transport retry must be idempotent")
			assert.Equal(t, channelrpm.Decision{RetryAfter: 60}, admit("A", "second"))
			assert.Equal(t, int64(1), status().Used, "a rejected model must not consume channel capacity")
			assert.True(t, admit("B", "third").Allowed)
			assert.True(t, admit("a", "case-sensitive").Allowed)
			assert.False(t, admit("B", "total-full").Allowed)
			assert.Equal(t, int64(3), status().Used)
			assert.Equal(t, int64(2), status().Skipped)
			limits.Total = 4
			assert.True(t, admit("B", "raised").Allowed, "raising the cap preserves existing counters")
			limits.Total = 1
			now = now.Add(59999 * time.Millisecond)
			assert.Equal(t, int64(1), admit("B", "lowered").RetryAfter)
			now = now.Add(time.Millisecond)
			assert.True(t, admit("B", "boundary").Allowed)
			assert.Equal(t, int64(1), status().Used)
			assert.Equal(t, int64(1), status().Skipped)
		})
	}
}

func TestAtomicConcurrentAdmission(t *testing.T) {
	for _, backend := range []string{"memory", "redis", "real-redis"} {
		t.Run(backend, func(t *testing.T) {
			previousEnabled, previousClient := common.RedisEnabled, common.RDB
			t.Cleanup(func() { common.RedisEnabled, common.RDB = previousEnabled, previousClient })
			common.RedisEnabled = backend != "memory"
			store := channelrpm.NewMemoryStore()
			if common.RedisEnabled {
				addr := os.Getenv("TEST_RPM_REDIS_ADDR")
				if backend == "redis" {
					addr = miniredis.RunT(t).Addr()
				} else if addr == "" {
					t.Skip("isolated Redis address not configured")
				}
				common.RDB = redis.NewClient(&redis.Options{Addr: addr, DB: 14, MaxRetries: -1})
				t.Cleanup(func() { require.NoError(t, common.RDB.Close()) })
			}
			id := int(time.Now().UnixNano())
			limits := &dto.ChannelRPMLimits{Total: 1, Models: map[string]int{"model": 1}}
			start := make(chan struct{})
			var wg sync.WaitGroup
			decisions := make([]channelrpm.Decision, 2)
			errs := make([]error, 2)
			for i := range 2 {
				wg.Go(func() {
					<-start
					if !common.RedisEnabled {
						decisions[i] = store.Try(id, "model", limits, strconv.Itoa(i), 100000)
					} else {
						decisions[i], errs[i] = channelrpm.Try(context.Background(), id, "model", limits, strconv.Itoa(i))
					}
				})
			}
			close(start)
			wg.Wait()
			require.NoError(t, errs[0])
			require.NoError(t, errs[1])
			assert.NotEqual(t, decisions[0].Allowed, decisions[1].Allowed, "exactly one concurrent request may consume the last slot")
			if common.RedisEnabled {
				statuses, err := channelrpm.ReadStatuses(context.Background(), map[int]*dto.ChannelRPMLimits{id: limits}, true)
				require.NoError(t, err)
				require.Len(t, statuses, 1)
				assert.Equal(t, int64(1), statuses[0].Used)
				assert.Equal(t, int64(1), statuses[0].Skipped)
				assert.Equal(t, int64(1), statuses[0].Models[0].Used)
			}
		})
	}
}

func TestHTTPAdmissionAndRoutingPolicy(t *testing.T) {
	require.NoError(t, i18n.Init())
	previous := common.RedisEnabled
	common.RedisEnabled = false
	t.Cleanup(func() { common.RedisEnabled = previous })
	service.InitHttpClient()
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(http.StatusBadGateway) }))
	defer upstream.Close()
	channelID := int(time.Now().UnixNano())
	limits := &dto.ChannelRPMLimits{Total: 2, Models: map[string]int{"mapped": 1}}
	newAttempt := func() (*gin.Context, *relaycommon.RelayInfo) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{OriginModelName: "alias", ChannelMeta: &relaycommon.ChannelMeta{ChannelId: channelID, UpstreamModelName: "mapped", ChannelSetting: dto.ChannelSettings{RPM: limits}}}
		service.RequestPolicy(c).BeginAttempt(&model.Channel{Id: channelID}, "default")
		return c, info
	}
	c, info := newAttempt()
	request, err := http.NewRequest(http.MethodPost, upstream.URL, strings.NewReader("{}"))
	require.NoError(t, err)
	response, err := channel.DoRequest(c, request, info)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	assert.Equal(t, 1, service.RequestPolicy(c).Attempts)
	c, info = newAttempt()
	body := &observedBody{Reader: strings.NewReader("{}")}
	request, err = http.NewRequest(http.MethodPost, upstream.URL, body)
	require.NoError(t, err)
	_, err = channel.DoRequest(c, request, info)
	require.True(t, service.IsChannelRPMError(err))
	assert.True(t, body.closed, "local admission failure must release outbound body resources")
	var rejection *channelrpm.Rejection
	require.True(t, errors.As(err, &rejection))
	assert.Equal(t, int32(1), calls.Load(), "a failed upstream send still consumes a slot")
	assert.Equal(t, 0, service.RequestPolicy(c).Attempts)
	assert.Equal(t, "skip", service.RequestPolicy(c).Events()[0].Decision.Action)
	assert.Equal(t, "60", c.Writer.Header().Get("Retry-After"))
	assert.False(t, service.ShouldDisableChannel(service.LastChannelRPMError(c)))
	service.ResetStatusCode(service.LastChannelRPMError(c), `{"429":200}`)
	assert.Equal(t, 429, service.LastChannelRPMError(c).StatusCode)
	assert.True(t, service.SkipChannelRPM(c, channelID))
	assert.False(t, service.SkipChannelRPM(c, channelID), "a full channel cannot be selected in a loop")
	service.GetChannelConstraints(c).AddPin(hostdto.ChannelPin{ChannelId: channelID, Source: hostdto.PinSourceToken})
	assert.False(t, service.SkipChannelRPM(c, channelID+1), "a pinned request cannot move channels")
}

func TestStoreFailureAndDisabledFastPath(t *testing.T) {
	require.NoError(t, i18n.Init())
	previousEnabled, previousClient := common.RedisEnabled, common.RDB
	common.RedisEnabled, common.RDB = true, nil
	t.Cleanup(func() { common.RedisEnabled, common.RDB = previousEnabled, previousClient })
	decision, err := channelrpm.Try(context.Background(), 1, "model", nil, "id")
	require.NoError(t, err)
	assert.True(t, decision.Allowed)
	_, err = channelrpm.Try(context.Background(), 1, "model", &dto.ChannelRPMLimits{Total: 1}, "id")
	require.Error(t, err)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 1, ChannelSetting: dto.ChannelSettings{RPM: &dto.ChannelRPMLimits{Total: 1}}}}
	apiErr := service.AdmitChannelRPM(c, info)
	require.NotNil(t, apiErr)
	assert.Equal(t, 503, apiErr.StatusCode)
	assert.False(t, service.SkipChannelRPM(c, 1), "one shared-store outage must not repeat the timeout for every candidate")
}

func TestValidateLimits(t *testing.T) {
	for _, limits := range []*dto.ChannelRPMLimits{{Total: -1}, {Total: 100001}, {Models: map[string]int{"": 1}}, {Models: map[string]int{" model": 1}}, {Models: map[string]int{"model": -1}}, {Models: map[string]int{"model": 100001}}, {Models: map[string]int{strings.Repeat("界", 171): 1}}} {
		assert.Error(t, limits.Validate())
	}
	assert.NoError(t, (&dto.ChannelRPMLimits{Total: 0, Models: map[string]int{"A": 1, "a": 2}}).Validate())
}

func BenchmarkMemoryAdmission(b *testing.B) {
	for _, mode := range []string{"allowed", "full"} {
		b.Run(mode, func(b *testing.B) {
			store := channelrpm.NewMemoryStore()
			limits := &dto.ChannelRPMLimits{Total: 1000, Models: map[string]int{"model": 1000}}
			if mode == "full" {
				limits.Total = 1
				store.Try(1, "model", limits, "seed", 100000)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				now := int64(100000)
				if mode == "allowed" {
					now += int64(i) * 61
				}
				store.Try(1, "model", limits, strconv.Itoa(i), now)
			}
		})
	}
}
func BenchmarkDisabledAdmission(b *testing.B) {
	b.ReportAllocs()
	for range b.N {
		_, _ = channelrpm.Try(context.Background(), 1, "model", nil, "")
	}
}
func BenchmarkRedisAdmission(b *testing.B) {
	addr := os.Getenv("TEST_RPM_REDIS_ADDR")
	if addr == "" {
		b.Skip("isolated Redis address not configured")
	}
	previousEnabled, previousClient := common.RedisEnabled, common.RDB
	common.RedisEnabled = true
	common.RDB = redis.NewClient(&redis.Options{Addr: addr, DB: 14, MaxRetries: -1})
	b.Cleanup(func() { _ = common.RDB.Close(); common.RedisEnabled, common.RDB = previousEnabled, previousClient })
	limits := &dto.ChannelRPMLimits{Total: 100000, Models: map[string]int{"model": 100000}}
	id := int(time.Now().UnixNano())
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		if _, err := channelrpm.Try(context.Background(), id, "model", limits, strconv.Itoa(i)); err != nil {
			b.Fatal(fmt.Errorf("admission: %w", err))
		}
	}
}

func TestUpstreamRPMErrorCodeRemainsAnUpstreamFailure(t *testing.T) {
	upstream := types.WithOpenAIError(types.OpenAIError{Type: "new_api_error", Code: "channel_rpm_limited", Message: "upstream full"}, 429)
	assert.False(t, service.IsChannelRPMError(upstream))
	assert.Equal(t, perfmetrics.OutcomeFailure, perfmetrics.ClassifyRelayOutcome(context.Background(), &relaycommon.RelayInfo{}, upstream))
	service.ResetStatusCode(upstream, `{"429":502}`)
	assert.Equal(t, 502, upstream.StatusCode)
}

func TestXunfeiWebSocketAdmission(t *testing.T) {
	require.NoError(t, i18n.Init())
	previous := common.RedisEnabled
	common.RedisEnabled = false
	t.Cleanup(func() { common.RedisEnabled = previous })
	for _, stream := range []bool{false, true} {
		t.Run(strconv.FormatBool(stream), func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			info := &relaycommon.RelayInfo{IsStream: stream, ChannelMeta: &relaycommon.ChannelMeta{ChannelId: int(time.Now().UnixNano()), ApiKey: "app|secret|key", UpstreamModelName: "Spark", ChannelSetting: dto.ChannelSettings{RPM: &dto.ChannelRPMLimits{Total: 1}}}}
			allowed, err := channelrpm.Try(context.Background(), info.ChannelId, "Spark", info.ChannelSetting.RPM, "seed")
			require.NoError(t, err)
			require.True(t, allowed.Allowed)
			adapter := &xunfei.Adaptor{}
			_, err = adapter.ConvertOpenAIRequest(c, info, &dto.GeneralOpenAIRequest{Model: "Spark"})
			require.NoError(t, err)
			usage, apiErr := adapter.DoResponse(c, nil, info)
			require.NotNil(t, apiErr)
			assert.Equal(t, 429, apiErr.StatusCode)
			assert.Nil(t, usage)
			assert.False(t, c.Writer.Written())
		})
	}
}

func BenchmarkDisabledHTTPAdmission(b *testing.B) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 1}}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		service.AdmitChannelRPM(c, info)
	}
}

type observedBody struct {
	io.Reader
	closed bool
}

func (b *observedBody) Close() error { b.closed = true; return nil }
