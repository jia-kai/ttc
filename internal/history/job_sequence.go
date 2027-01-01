package history

import (
	"context"
	"fmt"
)

// NextJobSequence allocates one job number across all actors, continuations
// and concurrent forks of session. Only the lineage root owns the counter,
// independent of transcript cursors and even when its entries are archived.
// Legacy random-prefix handles cannot collide with the new numbering.
func (s *Store) NextJobSequence(ctx context.Context, session string) (uint64, error) {
	var n uint64
	err := s.db.QueryRowContext(ctx, `UPDATE sessions
		SET metadata_json=json_set(metadata_json,'$.job_sequence',coalesce(json_extract(metadata_json,'$.job_sequence'),0)+1)
		WHERE id=(SELECT lineage_id FROM sessions WHERE id=?) AND id=lineage_id
		AND (json_type(metadata_json,'$.job_sequence') IS NULL OR
			(json_type(metadata_json,'$.job_sequence')='integer' AND
			 json_extract(metadata_json,'$.job_sequence') BETWEEN 0 AND 9223372036854775806))
		RETURNING json_extract(metadata_json,'$.job_sequence')`, session).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("allocate session job number: %w", err)
	}
	return n, nil
}
