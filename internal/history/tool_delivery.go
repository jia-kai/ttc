package history

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"ttc/internal/prompts"
	"ttc/internal/resultdelivery"
)

// ToolFinishEventSeq reads a foreground finish source from the structured,
// delivered subagent result, not from the execution record or model-facing text.
// A withheld result doesn't carry a finish source.
func ToolFinishEventSeq(name string, result json.RawMessage) int64 {
	if name != "subagent" {
		return 0
	}
	var child struct {
		Finish int64 `json:"finish_event_seq"`
	}
	if json.Unmarshal(result, &child) != nil || child.Finish <= 0 {
		return 0
	}
	return child.Finish
}

// decodeToolDelivery keeps legacy result JSON byte-for-byte, without parsing,
// normalizing, or projecting its text. An explicitly stored empty text is valid.
func decodeToolDelivery(encoded sql.NullString, legacy string) (resultdelivery.Delivery, error) {
	if !encoded.Valid {
		return resultdelivery.Delivery{Text: legacy}, nil
	}
	var delivery resultdelivery.Delivery
	if err := json.Unmarshal([]byte(encoded.String), &delivery); err != nil {
		return resultdelivery.Delivery{}, fmt.Errorf(prompts.HistoryToolDeliveryDecode, err)
	}
	return delivery, nil
}

// InspectToolModelText pages the exact original delivery from an already
// selected tool result entry. It verifies overflow without returning its contents.
// The caller selects authorized entry IDs as with InspectPage. Isolated actors'
// results aren't visible to main, but still carry model text, including legacy JSON.
func (s *Store) InspectToolModelText(ctx context.Context, id int64, offset, limit int) (InspectionPage, error) {
	page, err := newInspectionPage(id, offset, limit)
	if err != nil {
		return page, err
	}
	const query = `SELECT e.actor_id,e.kind,coalesce(c.name,'tool') || ' model text',
 CASE WHEN e.model_visible OR e.actor_id<>'main' THEN c.delivery_json END,
 CASE WHEN c.delivery_json IS NULL AND (e.model_visible OR e.actor_id<>'main') THEN c.result_json END
 FROM entries e LEFT JOIN tool_records r ON e.kind='tool_result' AND r.entry_id=e.id
 LEFT JOIN tool_calls c ON c.id=r.call_id WHERE e.id=?`
	var encoded, legacy sql.NullString
	if err := s.db.QueryRowContext(ctx, query, id).Scan(&page.Actor, &page.Kind, &page.Title, &encoded, &legacy); err != nil {
		return page, err
	}
	if !encoded.Valid && !legacy.Valid {
		return page, nil
	}
	delivery, err := decodeToolDelivery(encoded, legacy.String)
	if err != nil {
		return page, err
	}
	// Go's UTF-8 scan counts embedded NULs, unlike SQLite length/substr on TEXT.
	page.Text, page.Total = inspectionTextPage(delivery.Text, offset, limit)
	page.Supported = true
	page.ToolTextUnavailable = !delivery.Available()
	return page, ctx.Err()
}
