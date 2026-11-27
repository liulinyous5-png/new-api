package model

import (
	"context"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

func GetChannelRPMLimits(ctx context.Context, ids []int) (map[int]*dto.ChannelRPMLimits, error) {
	var channels []Channel
	query := ChannelScopeFromContext(ctx).Apply(DB.WithContext(ctx).Model(&Channel{}))
	if err := query.Select("id", "setting").Where("id IN ?", ids).Find(&channels).Error; err != nil {
		return nil, err
	}
	limits := make(map[int]*dto.ChannelRPMLimits)
	for _, channel := range channels {
		limit := channel.GetSetting().RPM
		if limit.Enabled() {
			limits[channel.Id] = limit
		}
	}
	return limits, nil
}
