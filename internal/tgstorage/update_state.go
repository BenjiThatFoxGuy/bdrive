package tgstorage

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/gotd/td/telegram/updates"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// UpdateState keeps a bot's update position in teldrive.kv, so messages sent
// while the server was down are delivered after a restart. Channel positions
// stay in memory: a listener only cares about private chats.
type UpdateState struct {
	db  *gorm.DB
	key string

	mu       sync.Mutex
	channels map[int64]int
}

var _ updates.StateStorage = (*UpdateState)(nil)

func NewUpdateState(db *gorm.DB, key string) *UpdateState {
	return &UpdateState{db: db, key: key, channels: map[int64]int{}}
}

func (s *UpdateState) GetState(ctx context.Context, _ int64) (updates.State, bool, error) {
	var rows []KeyValue
	if err := s.db.WithContext(ctx).Where("key = ?", s.key).Limit(1).Find(&rows).Error; err != nil || len(rows) == 0 {
		return updates.State{}, false, err
	}
	var state updates.State
	if err := json.Unmarshal(rows[0].Value, &state); err != nil {
		return updates.State{}, false, err
	}
	return state, true, nil
}

func (s *UpdateState) SetState(ctx context.Context, _ int64, state updates.State) error {
	value, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key"}},
		DoUpdates: clause.AssignmentColumns([]string{"value"}),
	}).Create(&KeyValue{Key: s.key, Value: value}).Error
}

func (s *UpdateState) change(ctx context.Context, userID int64, apply func(*updates.State)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, _, err := s.GetState(ctx, userID)
	if err != nil {
		return err
	}
	apply(&state)
	return s.SetState(ctx, userID, state)
}

func (s *UpdateState) SetPts(ctx context.Context, userID int64, pts int) error {
	return s.change(ctx, userID, func(state *updates.State) { state.Pts = pts })
}

func (s *UpdateState) SetQts(ctx context.Context, userID int64, qts int) error {
	return s.change(ctx, userID, func(state *updates.State) { state.Qts = qts })
}

func (s *UpdateState) SetDate(ctx context.Context, userID int64, date int) error {
	return s.change(ctx, userID, func(state *updates.State) { state.Date = date })
}

func (s *UpdateState) SetSeq(ctx context.Context, userID int64, seq int) error {
	return s.change(ctx, userID, func(state *updates.State) { state.Seq = seq })
}

func (s *UpdateState) SetDateSeq(ctx context.Context, userID int64, date, seq int) error {
	return s.change(ctx, userID, func(state *updates.State) { state.Date, state.Seq = date, seq })
}

func (s *UpdateState) GetChannelPts(_ context.Context, _, channelID int64) (int, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pts, ok := s.channels[channelID]
	return pts, ok, nil
}

func (s *UpdateState) SetChannelPts(_ context.Context, _, channelID int64, pts int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.channels[channelID] = pts
	return nil
}

func (s *UpdateState) ForEachChannels(context.Context, int64, func(context.Context, int64, int) error) error {
	return nil
}
