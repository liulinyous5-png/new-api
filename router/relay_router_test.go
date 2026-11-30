package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVertexGeminiRoutesEnforceTokenAndModelRestrictions(t *testing.T) {
	setupRelayRouterTestDB(t)
	user := model.User{Username: "vertex-user", Status: common.UserStatusEnabled, Group: "default", Quota: 100}
	require.NoError(t, model.DB.Create(&user).Error)
	for _, token := range []model.Token{
		{UserId: user.Id, Key: "vertexkey", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true, ModelLimitsEnabled: true, ModelLimits: "allowed-model"},
		{UserId: user.Id, Key: "expiredvertexkey", Status: common.TokenStatusEnabled, ExpiredTime: time.Now().Unix() - 60, UnlimitedQuota: true},
	} {
		require.NoError(t, model.DB.Create(&token).Error)
	}
	engine := gin.New()
	SetRelayRouter(engine)
	for _, prefix := range []string{
		"/v1/projects/client-project/locations/client-region/publishers/google/models/",
		"/v1beta1/projects/client-project/locations/client-region/publishers/google/models/",
		"/v1/publishers/google/models/",
		"/v1beta1/publishers/google/models/",
	} {
		for _, action := range []string{"generateContent", "streamGenerateContent"} {
			for _, auth := range []string{"missing", "expired", "bearer", "header", "query"} {
				t.Run(prefix+action+"/"+auth, func(t *testing.T) {
					url := prefix + "forbidden-model:" + action + "?alt=sse"
					if auth == "query" {
						url += "&key=vertexkey"
					}
					request := httptest.NewRequest(http.MethodPost, url, strings.NewReader(`{"model":"allowed-model","contents":[{"role":"user","parts":[{"text":"hello"}]}]}`))
					request.Header.Set("Content-Type", "application/json")
					want := http.StatusForbidden
					switch auth {
					case "missing":
						want = http.StatusUnauthorized
					case "expired":
						request.Header.Set("Authorization", "Bearer expiredvertexkey")
						want = http.StatusUnauthorized
					case "bearer":
						request.Header.Set("Authorization", "Bearer vertexkey")
					case "header":
						request.Header.Set("x-goog-api-key", "vertexkey")
					}
					recorder := httptest.NewRecorder()
					engine.ServeHTTP(recorder, request)
					assert.Equal(t, want, recorder.Code, recorder.Body.String())
					if want == http.StatusForbidden {
						assert.Contains(t, recorder.Body.String(), "forbidden-model")
					}
					assert.NotContains(t, recorder.Body.String(), "vertexkey")
				})
			}
		}
		for _, method := range []string{"countTokens", "predictLongRunning", "fetchPredictOperation", "unknown"} {
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, prefix+"allowed-model:"+method, nil))
			assert.Equal(t, http.StatusNotFound, recorder.Code, method)
		}
	}
}

func TestVertexGeminiNormalizationUsesExistingAuthentication(t *testing.T) {
	setupRelayRouterTestDB(t)
	user := model.User{Username: "vertex-normalization-user", Status: common.UserStatusEnabled, Group: "default", Quota: 100}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{UserId: user.Id, Key: "vertexnormalizationkey", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}).Error)
	engine := gin.New()
	engine.POST("/v1/projects/:project/locations/:location/publishers/google/models/:model", normalizeVertexGeminiRequest, middleware.TokenAuth(), func(c *gin.Context) {
		assert.Equal(t, "/v1beta/models/alias:streamGenerateContent", c.Request.URL.Path)
		assert.Equal(t, "sse", c.Query("alt"))
		assert.Equal(t, "client-project", c.Param("project"))
		assert.Equal(t, user.Id, c.GetInt("id"))
		c.Status(http.StatusNoContent)
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/projects/client-project/locations/global/publishers/google/models/alias:streamGenerateContent?alt=sse", nil)
	originalPath := request.URL.Path
	request.Header.Set("x-goog-api-key", "vertexnormalizationkey")
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, request)
	assert.Equal(t, http.StatusNoContent, recorder.Code)
	assert.Equal(t, originalPath, request.URL.Path)
}

func TestListModelsSupportsOpenAIAndGeminiAuthentication(t *testing.T) {
	setupRelayRouterTestDB(t)

	user := model.User{
		Username: "models-user",
		Status:   common.UserStatusEnabled,
		Group:    "default",
		Quota:    100,
	}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		UserId:         user.Id,
		Key:            "modelstestkey",
		Status:         common.TokenStatusEnabled,
		ExpiredTime:    -1,
		UnlimitedQuota: true,
	}).Error)

	engine := gin.New()
	SetRelayRouter(engine)

	tests := []struct {
		name           string
		path           string
		headerName     string
		expectedObject string
		expectedField  string
	}{
		{
			name:           "OpenAI bearer token",
			path:           "/v1/models",
			headerName:     "Authorization",
			expectedObject: "list",
			expectedField:  "data",
		},
		{
			name:          "Gemini API key header",
			path:          "/v1/models",
			headerName:    "x-goog-api-key",
			expectedField: "models",
		},
		{
			name:          "Gemini API key query",
			path:          "/v1/models?key=modelstestkey",
			expectedField: "models",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, test.path, nil)
			if test.headerName != "" {
				value := "modelstestkey"
				if test.headerName == "Authorization" {
					value = "Bearer " + value
				}
				request.Header.Set(test.headerName, value)
			}

			engine.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusOK, recorder.Code)
			var payload map[string]any
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
			assert.Contains(t, payload, test.expectedField)
			assert.NotContains(t, payload, "error")
			if test.expectedObject != "" {
				assert.Equal(t, test.expectedObject, payload["object"])
			}
		})
	}
}

func setupRelayRouterTestDB(t *testing.T) {
	t.Helper()

	gin.SetMode(gin.TestMode)
	require.NoError(t, i18n.Init())
	originalIsMasterNode := common.IsMasterNode
	originalRedisEnabled := common.RedisEnabled
	originalSQLitePath := common.SQLitePath
	originalMainDatabaseType := common.MainDatabaseType()
	originalLogDatabaseType := common.LogDatabaseType()
	originalSQLDSN, hadSQLDSN := os.LookupEnv("SQL_DSN")

	common.IsMasterNode = false
	common.RedisEnabled = false
	common.SQLitePath = fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, os.Setenv("SQL_DSN", "local"))
	require.NoError(t, model.InitDB())
	model.LOG_DB = model.DB
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.Ability{}))

	t.Cleanup(func() {
		if sqlDB, err := model.DB.DB(); err == nil {
			_ = sqlDB.Close()
		}
		common.IsMasterNode = originalIsMasterNode
		common.RedisEnabled = originalRedisEnabled
		common.SQLitePath = originalSQLitePath
		common.SetDatabaseTypes(originalMainDatabaseType, originalLogDatabaseType)
		if hadSQLDSN {
			require.NoError(t, os.Setenv("SQL_DSN", originalSQLDSN))
		} else {
			require.NoError(t, os.Unsetenv("SQL_DSN"))
		}
	})
}
