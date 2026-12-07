package workflows

// These private test writers retain the original 0.3.332 engine bodies. They
// create historical rows through the original admission/checkpoint transactions;
// no current record is relabeled to manufacture a historical positive.
import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

func legacyOracleBeginManagedSDKInvocation(ctx context.Context, run, inv, model string) error {
	if err := checkManagedProviderAuthority(ctx, run, inv, "claude-sdk"); err != nil {
		return err
	}
	store, binding, err := managedCodexUsageOwner(ctx, run, inv)
	if err != nil {
		return err
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = managedCodexUsageFence(ctx, tx, binding); err != nil {
		return err
	}
	identity, err := managedProviderUsageIdentity(ctx, tx, run, inv, "claude-sdk")
	if err != nil {
		return err
	}
	if identity.Model != "unknown" && identity.Model != model && model != "" {
		return fmt.Errorf("SDK model differs from original usage admission")
	}
	var count int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM usage_observations WHERE invocation_id=? AND observation_key=?`, inv, managedSDKAttemptKey).Scan(&count); err != nil {
		return err
	}
	if count != 0 {
		return fmt.Errorf("SDK original invocation cannot acquire another native attempt")
	}
	admission, err := managedCaptureAdmission(ctx, tx, binding, inv)
	if err != nil {
		return err
	}
	row := managedSDKAttemptRow{UsageObservation: UsageObservation{Scope: "invocation"}, Attempt: &managedSDKAttempt{RunID: run, InvocationID: inv, Profile: "claude-sdk@0.3.332/broker-stream-v1", Model: model, RequestedModel: model, Generation: binding.Generation, Owner: binding.Owner, Admission: admission, State: "active"}}
	raw, err := json.Marshal(row)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO usage_observations(invocation_id,observation_key,record) VALUES(?,?,?)`, inv, managedSDKAttemptKey, raw); err != nil {
		return err
	}
	return tx.Commit()
}

// BindManagedSDKModel records the pinned public initialization's once-resolved
// model before the bridge releases any task data. The requested selector stays
// immutable; retained cost/session identity must match the canonical model.

func legacyOracleSDKAttemptMatches(a *managedSDKAttempt, b runtimeexec.Binding, w Worker, msg WorkerMessage) bool {
	return a != nil && a.Profile == "claude-sdk@0.3.332/broker-stream-v1" && a.RunID == b.RunID && a.InvocationID == msg.ID && (a.Generation == b.Generation && a.Owner == b.Owner || a.LastGeneration == b.Generation && a.LastOwner == b.Owner) && a.Admission != nil && a.Admission.WorkerID == w.ID && a.Admission.MessageID == msg.ID && a.Admission.StartedAt.Equal(msg.StartedAt) && a.Admission.BoundarySHA256 == managedBoundaryDigest(w, msg) && w.Remaining >= 0 && w.Remaining <= a.Admission.RemainingCeiling
}

func (m *WorkerManager) legacyOracleSDKTerminalRecorder(w Worker, msg WorkerMessage, secrets map[string]string) managedSDKTerminalRecorder {
	return func(ctx context.Context, result SessionResult) error {
		if err := checkManagedProviderAuthority(ctx, w.RunID, msg.ID, "claude-sdk"); err != nil {
			return err
		}
		if result.Status != RunStatusSucceeded || result.ProviderStatus != "success" || result.ProviderVersion != "claude-agent-sdk@0.3.332" || result.SessionID == "" || !NormalizeUsage(usageUpdate(result.Outputs, true)).Complete {
			return fmt.Errorf("SDK terminal/accounting is incomplete")
		}
		result.Outputs, _ = redactValue(result.Outputs, secrets).(map[string]any)
		raw, err := json.Marshal(result)
		if err != nil {
			return err
		}
		limit := w.MaxOutput
		if limit == 0 {
			limit = m.Limits.MaxOutput
		}
		if limit <= 0 || len(raw) > limit {
			return fmt.Errorf("SDK terminal exceeds original output limit")
		}
		digest, err := managedResultDigest(result)
		if err != nil {
			return err
		}
		_, binding, err := managedCodexUsageOwner(ctx, w.RunID, msg.ID)
		if err != nil {
			return err
		}
		tx, err := m.Store.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = managedCodexUsageFence(ctx, tx, binding); err != nil {
			return err
		}
		fields, a, err := readManagedSDKAttempt(ctx, tx, msg.ID)
		if err != nil {
			return err
		}
		if !legacyOracleSDKAttemptMatches(a, binding, w, msg) || a.State != "active" {
			return fmt.Errorf("SDK original terminal admission changed")
		}
		if err = validateManagedSDKResponseTotals(ctx, tx, msg.ID, result); err != nil {
			return err
		}
		a.Terminal = &result
		a.State = "terminal"
		a.SessionID = result.SessionID
		a.TerminalSHA256 = digest
		if err = putManagedSDKAttempt(ctx, tx, msg.ID, fields, a); err != nil {
			return err
		}
		return tx.Commit()
	}
}

// CheckpointManagedSDKTerminal is callable only with the engine's private
// original-message closure; provider events/result fields cannot install it.
