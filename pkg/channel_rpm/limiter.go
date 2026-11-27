// Package channelrpm enforces the host's two-dimensional, rolling 60s limits.
package channelrpm

import (
	"container/list"
	"context"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/go-redis/redis/v8"
)

const windowMS int64 = 60000

//go:embed admit.lua
var admitLua string

//go:embed status.lua
var statusLua string
var admitScript = redis.NewScript(admitLua)
var memory = NewMemoryStore()

type Rejection struct {
	ChannelID   int
	RetryAfter  int64
	Unavailable bool
	Message     string
}

func (r *Rejection) Error() string {
	if r.Message != "" {
		return r.Message
	}
	if r.Unavailable {
		return "Channel RPM storage is unavailable"
	}
	return "Channel RPM limit reached"
}
func IsRejection(err error) bool { var rejection *Rejection; return errors.As(err, &rejection) }

type Decision struct {
	Allowed    bool
	RetryAfter int64
}

type ModelStatus struct {
	Model string `json:"model"`
	Used  int64  `json:"used"`
	Limit int    `json:"limit"`
}

type Status struct {
	ChannelID int           `json:"channel_id"`
	Used      int64         `json:"used"`
	Limit     int           `json:"limit"`
	Skipped   int64         `json:"skipped"`
	Models    []ModelStatus `json:"models"`
}

func keys(channelID int, model string) []string {
	prefix := "channel-rpm:{" + strconv.Itoa(channelID) + "}:"
	hash := sha256.Sum256([]byte(model))
	return []string{prefix + "total", fmt.Sprintf("%smodel:%x", prefix, hash), prefix + "skipped"}
}

// Try performs both checks and both writes as one atomic admission. A retry
// of an ambiguous Redis response reuses attemptID, never allocating twice.
func Try(ctx context.Context, channelID int, model string, limits *dto.ChannelRPMLimits, attemptID string) (Decision, error) {
	if limits == nil || (limits.Total == 0 && limits.Models[model] == 0) {
		return Decision{Allowed: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return Decision{}, err
	}
	if !common.RedisEnabled {
		return memory.Try(channelID, model, limits, attemptID, time.Now().UnixMilli()), nil
	}
	if common.RDB == nil {
		return Decision{}, fmt.Errorf("RPM storage is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	values, err := admitScript.Run(ctx, common.RDB, keys(channelID, model), limits.Total, limits.Models[model], attemptID).Int64Slice()
	if err != nil {
		return Decision{}, err
	}
	if len(values) != 2 {
		return Decision{}, fmt.Errorf("invalid RPM admission response")
	}
	return Decision{Allowed: values[0] == 1, RetryAfter: values[1]}, nil
}

// ReadStatuses pipelines the page's bounded channel list in one Redis round
// trip. Model counters are fetched only for the explicitly opened details.
func ReadStatuses(ctx context.Context, limits map[int]*dto.ChannelRPMLimits, includeModels bool) ([]Status, error) {
	result := make([]Status, 0, len(limits))
	if len(limits) == 0 {
		return result, nil
	}
	now := time.Now().UnixMilli()
	if !common.RedisEnabled {
		for id, limit := range limits {
			result = append(result, memory.Status(id, limit, includeModels, now))
		}
		return result, nil
	}
	if common.RDB == nil {
		return nil, fmt.Errorf("RPM storage is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	pipe := common.RDB.Pipeline()
	commands := make([]*redis.Cmd, 0, len(limits))
	for id, limit := range limits {
		status := Status{ChannelID: id, Limit: limit.Total, Models: []ModelStatus{}}
		channelKeys := keys(id, "")
		readKeys := []string{channelKeys[0], channelKeys[2]}
		if includeModels {
			for model, cap := range limit.Models {
				if cap <= 0 {
					continue
				}
				status.Models = append(status.Models, ModelStatus{Model: model, Limit: cap})
				readKeys = append(readKeys, keys(id, model)[1])
			}
		}
		// EVAL avoids NOSCRIPT retries of a pipeline after Redis failover.
		commands = append(commands, pipe.Eval(ctx, statusLua, readKeys))
		result = append(result, status)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	for i, command := range commands {
		values, err := command.Int64Slice()
		if err != nil {
			return nil, err
		}
		if len(values) != 2+len(result[i].Models) {
			return nil, fmt.Errorf("invalid RPM status response")
		}
		result[i].Used, result[i].Skipped = values[0], values[1]
		for j := range result[i].Models {
			result[i].Models[j].Used = values[j+2]
		}
	}
	return result, nil
}

type entry struct {
	id string
	at int64
}
type queue struct {
	entries []entry
	head    int
	ids     map[string]struct{}
}

func (q *queue) prune(now int64) {
	for q.head < len(q.entries) && q.entries[q.head].at <= now-windowMS {
		delete(q.ids, q.entries[q.head].id)
		q.entries[q.head] = entry{}
		q.head++
	}
	if q.head == len(q.entries) {
		q.entries, q.head, q.ids = nil, 0, nil
	}
}
func (q *queue) count() int { return len(q.entries) - q.head }
func (q *queue) add(id string, now int64) {
	if q.ids == nil {
		q.ids = make(map[string]struct{})
	}
	if _, exists := q.ids[id]; exists {
		return
	}
	if q.head > 1024 && q.head >= len(q.entries)/2 {
		q.entries = append([]entry(nil), q.entries[q.head:]...)
		q.head = 0
	}
	q.entries = append(q.entries, entry{id: id, at: now})
	q.ids[id] = struct{}{}
}
func (q *queue) retryAfter(limit int, now int64) int64 {
	if limit <= 0 || q.count() < limit {
		return 0
	}
	return max(1, (q.entries[len(q.entries)-limit].at+windowMS-now+999)/1000)
}

type secondCount struct {
	second int64
	count  int64
}
type channelWindow struct {
	id     int
	total  queue
	models map[string]*queue
	skips  [61]secondCount
	last   int64
}
type shard struct {
	sync.Mutex
	channels map[int]*list.Element
	lru      list.List
}
type MemoryStore struct{ shards [64]shard }

func NewMemoryStore() *MemoryStore {
	s := &MemoryStore{}
	for i := range s.shards {
		s.shards[i].channels = make(map[int]*list.Element)
	}
	return s
}

// channel expires idle channels through a shard LRU, without a global scan or
// a goroutine per channel. Each caller holds the shard lock.
func (s *shard) channel(id int, now int64) *channelWindow {
	for old := s.lru.Back(); old != nil; old = s.lru.Back() {
		window := old.Value.(*channelWindow)
		if now-window.last < windowMS+1000 {
			break
		}
		delete(s.channels, window.id)
		s.lru.Remove(old)
	}
	element := s.channels[id]
	if element == nil {
		window := &channelWindow{id: id, models: make(map[string]*queue)}
		element = s.lru.PushFront(window)
		s.channels[id] = element
	} else {
		s.lru.MoveToFront(element)
	}
	w := element.Value.(*channelWindow)
	// Cleanup idle models when the second changes, not on every request.
	if w.last/1000 != now/1000 {
		for name, q := range w.models {
			q.prune(now)
			if q.count() == 0 {
				delete(w.models, name)
			}
		}
	}
	w.last = now
	w.total.prune(now)
	return w
}

func (s *MemoryStore) Try(id int, model string, limits *dto.ChannelRPMLimits, attemptID string, now int64) Decision {
	part := &s.shards[uint(id)%uint(len(s.shards))]
	part.Lock()
	defer part.Unlock()
	w := part.channel(id, now)
	q := w.models[model]
	_, totalSeen := w.total.ids[attemptID]
	modelSeen := false
	if q != nil {
		q.prune(now)
		_, modelSeen = q.ids[attemptID]
	}
	if (limits.Total == 0 || totalSeen) && (limits.Models[model] == 0 || modelSeen) {
		return Decision{Allowed: true}
	}
	var wait int64
	if !totalSeen {
		wait = w.total.retryAfter(limits.Total, now)
	}
	if !modelSeen && q != nil {
		wait = max(wait, q.retryAfter(limits.Models[model], now))
	}
	if wait > 0 {
		second := now / 1000
		count := &w.skips[second%61]
		if count.second != second {
			*count = secondCount{second: second}
		}
		count.count++
		return Decision{RetryAfter: wait}
	}
	if limits.Total > 0 {
		w.total.add(attemptID, now)
	}
	if limits.Models[model] > 0 {
		if q == nil {
			q = &queue{}
		}
		q.add(attemptID, now)
		w.models[model] = q
	}
	return Decision{Allowed: true}
}

func (s *MemoryStore) Status(id int, limits *dto.ChannelRPMLimits, includeModels bool, now int64) Status {
	part := &s.shards[uint(id)%uint(len(s.shards))]
	part.Lock()
	defer part.Unlock()
	w := part.channel(id, now)
	status := Status{ChannelID: id, Used: int64(w.total.count()), Limit: limits.Total, Models: []ModelStatus{}}
	for _, count := range w.skips {
		if count.second > now/1000-60 {
			status.Skipped += count.count
		}
	}
	if includeModels {
		for model, limit := range limits.Models {
			if limit == 0 {
				continue
			}
			var used int64
			if q := w.models[model]; q != nil {
				q.prune(now)
				used = int64(q.count())
			}
			status.Models = append(status.Models, ModelStatus{Model: model, Used: used, Limit: limit})
		}
	}
	return status
}
