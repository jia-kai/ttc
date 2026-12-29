package history

import (
	"context"
	"encoding/hex"
	"fmt"

	"ttc/internal/history/capture"
	"ttc/internal/history/references"
)

// collectArtifacts requires exclusive lifetime use from root discovery through
// sweep. Otherwise a writer could publish a reference after we marked its cut.
func (s *Store) collectArtifacts(ctx context.Context, report func(MaintenanceProgress)) error {
	reportMaintenance(report, "cas-mark", 0, 0)
	transcripts := make(map[string]bool)
	live, err := s.reachableArtifacts(ctx, transcripts, report)
	if err != nil {
		return fmt.Errorf("trace history artifacts: %w", err)
	}
	// Prepared but unpublished items can become unreachable.
	defer func() {
		s.boundaryItems.reset()
		s.gcGeneration.Add(1)
	}()
	if err := s.cas.Sweep(ctx, live, func(done, total int64) {
		reportMaintenance(report, "cas-sweep", done, total)
	}); err != nil {
		return fmt.Errorf("sweep history artifacts: %w", err)
	}
	return s.sweepTranscripts(ctx, transcripts)
}

func (s *Store) reachableArtifacts(ctx context.Context, transcripts map[string]bool, report func(MaintenanceProgress)) (map[[32]byte]struct{}, error) {
	live := make(map[[32]byte]struct{})
	mark := func(id string) error {
		var key [32]byte
		if len(id) != hex.EncodedLen(len(key)) {
			return fmt.Errorf("invalid object ID length: %d", len(id))
		}
		if _, err := hex.Decode(key[:], []byte(id)); err != nil {
			return err
		}
		if _, ok := live[key]; !ok {
			live[key] = struct{}{}
			if len(live)%4096 == 0 {
				reportMaintenance(report, "cas-mark", int64(len(live)), 0)
			}
		}
		return ctx.Err()
	}
	walker := capture.NewWalker(s.cas, mark)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	err = references.Walk(ctx, tx, transcripts, func(kind references.Kind, id string) error {
		switch kind {
		case references.Blob:
			return mark(id)
		case references.Manifest:
			return walker.Manifest(id)
		case references.Items:
			return walker.Items(id)
		default:
			return fmt.Errorf("unknown history reference kind %v", kind)
		}
	})
	if err != nil {
		return nil, err
	}
	return live, nil
}
