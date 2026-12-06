package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
)

// This is private authority in the existing input journal, never public gate
// JSON, an event, a workflow input or a grant carried to a later gate.
type pendingInputRetry struct {
	Version        int                     `json:"version"`
	Origin         string                  `json:"origin"`
	Generation     int64                   `json:"generation"`
	Snapshot       string                  `json:"snapshot_sha256"`
	Gates          []pendingInputRetryGate `json:"gates"`
	Known          []pendingInputRetryGate `json:"known_gates"`
	UsedGeneration int64                   `json:"used_generation,omitempty"`
	Answers        map[string]string       `json:"accepted_answers,omitempty"`
}
type pendingInputRetryGate struct {
	ID          string `json:"id"`
	Run         string `json:"run"`
	Generation  int64  `json:"generation"`
	Fingerprint string `json:"fingerprint"`
	Evidence    string `json:"evidence"`
}
type inputGateJSON ExternalInputGate
type privateInputGate struct {
	inputGateJSON
	Retry *pendingInputRetry `json:"pending_retry_uncertain,omitempty"`
}

func marshalInputGate(g ExternalInputGate) ([]byte, error) {
	if g.retryAck == nil {
		return json.Marshal(g)
	}
	return json.Marshal(privateInputGate{inputGateJSON: inputGateJSON(g), Retry: g.retryAck})
}
func decodeInputGate(raw []byte, g *ExternalInputGate) error {
	var record privateInputGate
	if err := decodeJSONWithNumbers(raw, &record); err != nil {
		return err
	}
	*g = ExternalInputGate(record.inputGateJSON)
	g.retryAck = record.Retry
	return nil
}
func pendingRetryGates(ctx context.Context, tx *sql.Tx, origin string) ([]ExternalInputGate, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id FROM input_gates WHERE origin_id=? ORDER BY id", origin)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	out := make([]ExternalInputGate, 0, len(ids))
	for _, id := range ids {
		g, err := loadInput(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, nil
}
func pendingRetryIdentity(ctx context.Context, tx *sql.Tx, run Run) (*pendingInputRetry, error) {
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT snapshot FROM runs WHERE id=? AND origin_id=? AND generation=?", run.ID, run.ID, run.Generation).Scan(&raw); err != nil {
		return nil, err
	}
	var snapshot Snapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return nil, err
	}
	// Validate the exact retained original deadline. Absence is the historical
	// action-v1 contract; a recorded end is never replaced or extended.
	bounded, cancel, err := WithOriginalCallerDeadline(ctx, snapshot.CallerDeadline)
	if err != nil {
		return nil, err
	}
	defer cancel()
	if err = bounded.Err(); err != nil {
		return nil, err
	}
	return &pendingInputRetry{Version: 1, Origin: run.ID, Generation: run.Generation, Snapshot: digestBytes(raw)}, nil
}
func grantPendingInputRetry(ctx context.Context, tx *sql.Tx, run Run) error {
	grant, err := pendingRetryIdentity(ctx, tx, run)
	if err != nil {
		return err
	}
	gates, err := pendingRetryGates(ctx, tx, run.ID)
	if err != nil {
		return err
	}
	for _, g := range gates {
		grant.Known = append(grant.Known, pendingInputRetryGate{g.ID, g.RunID, g.Generation, g.Fingerprint, g.EvidenceID})
		if g.State == "pending" {
			grant.Gates = append(grant.Gates, pendingInputRetryGate{g.ID, g.RunID, g.Generation, g.Fingerprint, g.EvidenceID})
		}
	}
	if len(grant.Gates) == 0 {
		return fmt.Errorf("original pending input gate required for retry acknowledgement")
	}
	for _, g := range gates {
		if g.State != "pending" {
			continue
		}
		if g.retryAck != nil {
			if !reflect.DeepEqual(g.retryAck, grant) {
				return fmt.Errorf("original pending retry acknowledgement changed")
			}
			continue
		}
		g.retryAck = grant
		raw, err := marshalInputGate(g)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE input_gates SET record=? WHERE id=? AND state='pending'", raw, g.ID); err != nil {
			return err
		}
	}
	return nil
}
func consumePendingInputRetry(ctx context.Context, tx *sql.Tx, run Run) (bool, error) {
	gates, err := pendingRetryGates(ctx, tx, run.ID)
	if err != nil {
		return false, err
	}
	var grant *pendingInputRetry
	for _, g := range gates {
		if g.retryAck != nil {
			grant = g.retryAck
			break
		}
	}
	if grant == nil || grant.UsedGeneration != 0 {
		return false, nil
	}
	current, err := pendingRetryIdentity(ctx, tx, run)
	if err != nil {
		return false, err
	}
	if grant.Version != 1 || grant.Origin != current.Origin || grant.Generation != current.Generation || grant.Snapshot != current.Snapshot || len(grant.Gates) == 0 {
		return false, fmt.Errorf("stale original pending retry acknowledgement")
	}
	if len(grant.Known) != len(gates) {
		return false, fmt.Errorf("original gate set changed after retry acknowledgement")
	}
	known := map[string]pendingInputRetryGate{}
	for _, want := range grant.Known {
		if _, exists := known[want.ID]; exists {
			return false, fmt.Errorf("duplicate original known retry gate")
		}
		known[want.ID] = want
	}
	selected := map[string]pendingInputRetryGate{}
	for _, want := range grant.Gates {
		if _, exists := selected[want.ID]; exists {
			return false, fmt.Errorf("duplicate original pending retry gate")
		}
		selected[want.ID] = want
	}
	for _, g := range gates {
		if known[g.ID] != (pendingInputRetryGate{g.ID, g.RunID, g.Generation, g.Fingerprint, g.EvidenceID}) {
			return false, fmt.Errorf("original known gate identity changed")
		}
		want, exists := selected[g.ID]
		if !exists {
			// Previously consumed gates may remain historical. A new unanswered or
			// accepted gate cannot inherit this original gate's acknowledgement.
			if g.State != "consumed" || g.retryAck != nil {
				return false, fmt.Errorf("different gate cannot inherit pending retry acknowledgement")
			}
			continue
		}
		actual := pendingInputRetryGate{g.ID, g.RunID, g.Generation, g.Fingerprint, g.EvidenceID}
		if actual != want || g.OriginID != run.ID || g.State != "accepted" || g.Answer == nil || g.Answer.AnswerID == "" || g.Answer.EvidenceID != g.EvidenceID || !reflect.DeepEqual(g.retryAck, grant) {
			return false, fmt.Errorf("original accepted gate required for pending retry acknowledgement")
		}
		delete(selected, g.ID)
	}
	if len(selected) != 0 {
		return false, fmt.Errorf("original pending retry gate missing")
	}
	// Retain an inert receipt of this exact admission for structural child
	// reentry. It cannot grant a second execution or a later gate any authority.
	grant.UsedGeneration = run.Generation + 1
	grant.Answers = map[string]string{}
	for _, g := range gates {
		if g.retryAck != nil {
			grant.Answers[g.ID] = actionHash(g.Answer)
		}
	}
	for _, g := range gates {
		if g.retryAck == nil {
			continue
		}
		g.retryAck = grant
		raw, err := marshalInputGate(g)
		if err != nil {
			return false, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE input_gates SET record=? WHERE id=? AND state='accepted'", raw, g.ID); err != nil {
			return false, err
		}
	}
	return true, nil
}

// pendingInputRetryContinuation authenticates the consumed acknowledgement for
// only its admitted generation. This read cannot queue work or grant retry.
func (s *SQLiteStore) pendingInputRetryContinuation(ctx context.Context, origin string) (map[string]bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = checkFence(ctx, tx); err != nil {
		return nil, err
	}
	var generation int64
	var retry bool
	if err = tx.QueryRowContext(ctx, `SELECT r.generation,e.retry_uncertain FROM runs r JOIN executions e ON e.run_id=r.id AND e.generation=r.generation WHERE r.id=? AND r.origin_id=r.id`, origin).Scan(&generation, &retry); err != nil {
		return nil, err
	}
	if fence, ok := ctx.Value(fenceKey{}).(executionFence); ok && (fence.id != origin || fence.generation != generation) {
		return nil, ErrStaleExecution
	}
	if !retry {
		return nil, nil
	}
	current, err := pendingRetryIdentity(ctx, tx, Run{ID: origin, Generation: generation})
	if err != nil {
		return nil, err
	}
	gates, err := pendingRetryGates(ctx, tx, origin)
	if err != nil {
		return nil, err
	}
	var receipt *pendingInputRetry
	for _, g := range gates {
		if g.retryAck != nil {
			receipt = g.retryAck
			break
		}
	}
	if receipt == nil || receipt.Version != 1 || receipt.Origin != origin || receipt.UsedGeneration != generation || receipt.Generation+1 != generation || receipt.Snapshot != current.Snapshot || len(receipt.Gates) == 0 || len(receipt.Known) != len(gates) || len(receipt.Answers) != len(receipt.Gates) {
		return nil, nil
	}
	known := map[string]pendingInputRetryGate{}
	for _, g := range receipt.Known {
		if _, exists := known[g.ID]; exists {
			return nil, nil
		}
		known[g.ID] = g
	}
	selected := map[string]pendingInputRetryGate{}
	for _, g := range receipt.Gates {
		if _, exists := selected[g.ID]; exists {
			return nil, nil
		}
		selected[g.ID] = g
	}
	accepted := map[string]bool{}
	for _, g := range gates {
		actual := pendingInputRetryGate{g.ID, g.RunID, g.Generation, g.Fingerprint, g.EvidenceID}
		if known[g.ID] != actual {
			return nil, nil
		}
		want, exists := selected[g.ID]
		if !exists {
			if g.State != "consumed" || g.retryAck != nil {
				return nil, nil
			}
			continue
		}
		if actual != want || g.OriginID != origin || g.Answer == nil || g.Answer.AnswerID == "" || g.Answer.EvidenceID != g.EvidenceID || receipt.Answers[g.ID] != actionHash(g.Answer) {
			return nil, nil
		}
		switch g.State {
		case "accepted":
			if !reflect.DeepEqual(g.retryAck, receipt) {
				return nil, nil
			}
			accepted[g.ID] = true
		case "consumed":
			// Another original gate may have completed in this same admitted
			// generation. Its retained answer must match the shared receipt.
			if g.retryAck != nil {
				return nil, nil
			}
		default:
			return nil, nil
		}
		delete(selected, g.ID)
	}
	if len(selected) != 0 {
		return nil, nil
	}
	return accepted, nil
}
