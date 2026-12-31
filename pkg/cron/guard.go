package cron

import (
	"gorm.io/gorm"
)

// UnreferencedMessages returns the ids in channelID that no file still needs.
//
// Deduplicated files, replayed uploads and transforms can all point several rows
// at one Telegram message, so every physical delete has to go through this.
// Files already waiting for deletion do not count as references.
func UnreferencedMessages(db *gorm.DB, channelID int64, ids []int) ([]int, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var referenced []int
	if err := db.Raw(`
		SELECT DISTINCT (p->>'id')::bigint
		FROM teldrive.files f
		CROSS JOIN LATERAL jsonb_array_elements(
			CASE WHEN jsonb_typeof(f.parts) = 'array' THEN f.parts ELSE '[]'::jsonb END
		) AS p
		WHERE f.channel_id = ?
		  AND f.status IS DISTINCT FROM 'pending_deletion'
		  AND (p->>'id')::bigint IN ?`, channelID, ids).Scan(&referenced).Error; err != nil {
		return nil, err
	}
	keep := make(map[int]struct{}, len(referenced))
	for _, id := range referenced {
		keep[id] = struct{}{}
	}
	out := make([]int, 0, len(ids))
	seen := make(map[int]struct{}, len(ids))
	for _, id := range ids {
		if _, ok := keep[id]; ok || id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}
