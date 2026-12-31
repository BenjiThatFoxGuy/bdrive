package cron

import (
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"gorm.io/gorm"
)

// UnreferencedMessages returns the ids in channelID that nothing still needs.
//
// Deduplicated files, replayed uploads and transforms can all point several rows
// at one Telegram message, so every physical delete has to go through this.
// A file needs its parts unless it is waiting for deletion. An upload in
// progress needs its parts if they were recorded after liveSince, or for as long
// as it still has staged bytes; superseded
// ("orphan:") and replaced ("transform:") rows never count.
func UnreferencedMessages(db *gorm.DB, channelID int64, ids []int, liveSince time.Time) ([]int, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	// One array parameter: a folder delete can exceed the 65535 bind limit.
	wanted := make([]int64, len(ids))
	for i, id := range ids {
		wanted[i] = int64(id)
	}
	array := pgtype.Array[int64]{
		Elements: wanted, Valid: true,
		Dims: []pgtype.ArrayDimension{{Length: int32(len(wanted)), LowerBound: 1}},
	}
	var referenced []int
	if err := db.Raw(`
		SELECT (p->>'id')::bigint
		FROM teldrive.files f
		CROSS JOIN LATERAL jsonb_array_elements(
			CASE WHEN jsonb_typeof(f.parts) = 'array' THEN f.parts ELSE '[]'::jsonb END
		) AS p
		WHERE f.channel_id = ?
		  AND f.status IS DISTINCT FROM 'pending_deletion'
		  AND (p->>'id')::bigint = ANY(?)
		UNION
		SELECT part_id FROM teldrive.uploads
		WHERE channel_id = ?
		  AND (created_at >= ? OR EXISTS (
		       SELECT 1 FROM teldrive.upload_staging s
		       WHERE s.user_id = uploads.user_id AND s.upload_id = uploads.upload_id))
		  AND upload_id NOT LIKE 'orphan:%'
		  AND upload_id NOT LIKE 'transform:%'
		  AND part_id = ANY(?)`,
		channelID, array, channelID, liveSince.UTC(), array).Scan(&referenced).Error; err != nil {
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
