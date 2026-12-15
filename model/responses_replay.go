package model

import (
	"context"
	"errors"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// A chain owns the expiry for every branch. Only the derived session key is
// stored, never the client's session header or upstream credentials.
type ResponsesReplayChain struct {
	ID         int64 `gorm:"primaryKey"`
	UserID     int
	TokenID    int
	SessionKey string `gorm:"type:varchar(64)"`
	Route      string `gorm:"type:varchar(64)"`
	ChannelID  int
	GroupName  string
	ModelName  string
	ExpiresAt  int64 `gorm:"index"`
}

// Each immutable turn stores just its own messages. The bounded materialized
// path contains ancestor primary keys, so a fork does not require recursive
// SQL, a query per turn, or loading any sibling messages.
type ResponsesReplayTurn struct {
	ID         int64  `gorm:"primaryKey"`
	ChainID    int64  `gorm:"index"`
	ResponseID string `gorm:"type:varchar(128);uniqueIndex"`
	ParentID   int64
	Ancestors  string `gorm:"type:text"`
	Depth      int
	PathBytes  int
	Input      ReplayText
	Output     ReplayText
	CreatedAt  int64
}

type ReplayText string

func (ReplayText) GormDataType() string { return "string" }
func (ReplayText) GormDBDataType(db *gorm.DB, _ *schema.Field) string {
	if db.Dialector.Name() == "mysql" {
		return "LONGTEXT"
	}
	return "TEXT"
}

var ErrResponsesReplayNotFound = errors.New("previous_response_id is unavailable for this request")

func FindResponsesReplay(ctx context.Context, responseID string, userID, tokenID int, now int64) (*ResponsesReplayChain, *ResponsesReplayTurn, error) {
	if DB == nil {
		return nil, nil, errors.New("local responses replay storage unavailable")
	}
	db := DB.WithContext(ctx)
	var turn ResponsesReplayTurn
	err := db.Omit("input", "output").Where("response_id = ?", responseID).Take(&turn).Error
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && turn.ResponseID != responseID) {
		return nil, nil, ErrResponsesReplayNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	var chain ResponsesReplayChain
	err = db.Where("id = ? AND user_id = ? AND token_id = ? AND expires_at > ?", turn.ChainID, userID, tokenID, now).Take(&chain).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, ErrResponsesReplayNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	return &chain, &turn, nil
}

// LoadResponsesReplay reads the exact path in chunks within SQLite's bound
// parameter limit. Validate parent pointers, byte accounting and depth before
// returning any history to the caller.
func LoadResponsesReplay(ctx context.Context, parent *ResponsesReplayTurn, maxDepth, maxBytes int) ([]ResponsesReplayTurn, string, error) {
	if parent.Depth < 1 || parent.Depth >= maxDepth || parent.PathBytes < 0 || parent.PathBytes > maxBytes || len(parent.Ancestors) > maxDepth*22 {
		return nil, "", ErrResponsesReplayNotFound
	}
	var ids []int64
	if common.UnmarshalJsonStr(parent.Ancestors, &ids) != nil || len(ids) != parent.Depth-1 {
		return nil, "", ErrResponsesReplayNotFound
	}
	ids = append(ids, parent.ID)
	path, err := common.Marshal(ids)
	if err != nil {
		return nil, "", err
	}
	history := make([]ResponsesReplayTurn, 0, len(ids))
	var previous int64
	total := 0
	for len(ids) > 0 {
		chunk := ids[:min(64, len(ids))]
		var rows []ResponsesReplayTurn
		if err := DB.WithContext(ctx).Select("id", "parent_id", "depth", "input", "output", "path_bytes").Where("chain_id = ? AND id IN ?", parent.ChainID, chunk).Order("id").Find(&rows).Error; err != nil {
			return nil, "", err
		}
		if len(rows) != len(chunk) {
			return nil, "", ErrResponsesReplayNotFound
		}
		for i, row := range rows {
			total += len(row.Input) + len(row.Output)
			if row.ID != chunk[i] || row.ParentID != previous || row.Depth != len(history)+1 || total != row.PathBytes || total > maxBytes {
				return nil, "", ErrResponsesReplayNotFound
			}
			previous = row.ID
			history = append(history, row)
		}
		ids = ids[len(chunk):]
	}
	return history, string(path), nil
}

func InsertResponsesReplay(ctx context.Context, chain *ResponsesReplayChain, turn *ResponsesReplayTurn) error {
	if DB == nil {
		return errors.New("local responses replay storage unavailable")
	}
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if chain.ID == 0 {
			if err := tx.Create(chain).Error; err != nil {
				return err
			}
		} else {
			var live ResponsesReplayChain
			err := lockForUpdate(tx).Where("id = ? AND expires_at > ?", chain.ID, turn.CreatedAt).Take(&live).Error
			if err != nil {
				return err
			}
			if live.ExpiresAt < chain.ExpiresAt {
				if err := tx.Model(&live).Update("expires_at", chain.ExpiresAt).Error; err != nil {
					return err
				}
			}
		}
		turn.ChainID = chain.ID
		if err := tx.Create(turn).Error; err != nil {
			return err
		}
		return purgeExpiredReplay(tx, turn.CreatedAt)
	})
}

func purgeExpiredReplay(tx *gorm.DB, now int64) error {
	var expired []ResponsesReplayChain
	if err := lockForUpdate(tx).Where("expires_at <= ?", now).Order("expires_at, id").Limit(1).Find(&expired).Error; err != nil || len(expired) == 0 {
		return err
	}
	var ids []int64
	if err := tx.Model(&ResponsesReplayTurn{}).Where("chain_id = ?", expired[0].ID).Limit(257).Pluck("id", &ids).Error; err != nil {
		return err
	}
	if len(ids) > 0 {
		if err := tx.Where("id IN ?", ids[:min(256, len(ids))]).Delete(&ResponsesReplayTurn{}).Error; err != nil {
			return err
		}
	}
	if len(ids) <= 256 {
		return tx.Delete(&expired[0]).Error
	}
	return nil
}
