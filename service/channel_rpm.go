package service

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	channelrpm "github.com/QuantumNous/new-api/pkg/channel_rpm"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// AdmitChannelRPM is called after conversion/validation, immediately before
// sending inference. Querying tasks, downloading media and fetching credentials
// do not use this boundary. It does no database I/O.
func AdmitChannelRPM(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	if info == nil || info.ChannelMeta == nil || info.ChannelId <= 0 {
		return nil
	}
	if info.RPMAdmitted {
		return nil
	}
	limits := info.ChannelSetting.RPM
	if limits == nil || (limits.Total == 0 && limits.Models[info.UpstreamModelName] == 0) {
		if LastChannelRPMError(c) != nil {
			c.Writer.Header().Del("Retry-After")
			c.Set("channel_rpm_last_error", nil)
		}
		return nil
	}
	if info.RPMAdmissionID == "" {
		info.RPMAdmissionID = uuid.NewString()
	}
	decision, err := channelrpm.Try(c.Request.Context(), info.ChannelId, info.UpstreamModelName, limits, info.RPMAdmissionID)
	if err == nil && decision.Allowed {
		info.RPMAdmitted = true
		c.Writer.Header().Del("Retry-After")
		c.Set("channel_rpm_last_error", nil)
		return nil
	}
	if c.Request.Context().Err() != nil {
		return types.NewError(c.Request.Context().Err(), types.ErrorCodeDoRequestFailed, types.ErrOptionWithSkipRetry())
	}
	rejection := &channelrpm.Rejection{ChannelID: info.ChannelId, RetryAfter: max(1, decision.RetryAfter), Unavailable: err != nil}
	code, status, message := types.ErrorCode("channel_rpm_limited"), http.StatusTooManyRequests, "rate_limit.channel_rpm"
	if rejection.Unavailable {
		code, status, message = "channel_rpm_unavailable", http.StatusServiceUnavailable, "rate_limit.channel_rpm_unavailable"
	}
	// Hide infrastructure details while retaining the typed cause for wrappers.
	rejection.Message = i18n.T(c, message)
	apiErr := types.NewErrorWithStatusCode(rejection, code, status, types.ErrOptionWithSkipRetry())
	RequestPolicy(c).RejectChannelAttempt(info.ChannelId, string(code))
	if previous := LastChannelRPMError(c); previous != nil && !rejection.Unavailable {
		var previousRejection *channelrpm.Rejection
		if errors.As(previous, &previousRejection) && previousRejection.RetryAfter < rejection.RetryAfter {
			apiErr = previous
			rejection = previousRejection
		}
	}
	c.Header("Retry-After", strconv.FormatInt(rejection.RetryAfter, 10))
	c.Set("channel_rpm_last_error", apiErr)
	return apiErr
}

// Only locally created rejections bypass retry and failure accounting. An
// upstream may return the same public error code and must remain an upstream failure.
func IsChannelRPMError(err error) bool {
	return channelrpm.IsRejection(err)
}

func LastChannelRPMError(c *gin.Context) *types.NewAPIError {
	value, exists := c.Get("channel_rpm_last_error")
	if !exists {
		return nil
	}
	err, _ := value.(*types.NewAPIError)
	return err
}

// SkipChannelRPM keeps candidate selection separate from actual upstream
// retries. The filter prevents revisiting a full channel and bounds the search.
func SkipChannelRPM(c *gin.Context, channelID int) bool {
	state := RequestPolicy(c)
	// A shared store outage affects every limited channel. Do not multiply
	// the timeout by the number of routing candidates.
	if err := LastChannelRPMError(c); err != nil && err.GetErrorCode() == "channel_rpm_unavailable" {
		return false
	}
	constraints := GetChannelConstraints(c)
	if _, pinned, _ := constraints.ResolvedPin(); pinned || state.SessionMode == "strict" {
		return false
	}
	if _, pinned := c.Get("specific_channel_id"); pinned {
		return false
	}
	var excluded map[int]bool
	for _, filter := range constraints.Filters {
		if filter.Kind == dto.FilterChannelRPM {
			excluded = filter.ExcludedChannelIDs
			break
		}
	}
	if excluded == nil {
		excluded = make(map[int]bool)
		constraints.AddFilter(dto.ChannelFilter{Kind: dto.FilterChannelRPM, ExcludedChannelIDs: excluded})
	}
	if excluded[channelID] || c.Request.Context().Err() != nil {
		return false
	}
	excluded[channelID] = true
	return true
}
