package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
)

const maxNativeHandleRows = 8192
const maxNativeHandleReadBytes = 64 << 20

type nativeHandleNode struct {
	RunID string `json:"run_id"`
	JobID string `json:"job_id"`
}

type nativeHandleScope struct {
	Version            int                `json:"version"`
	RootID             string             `json:"root_run_id"`
	NativePlanIdentity string             `json:"native_plan_identity"`
	CaptureIdentity    string             `json:"capture_identity"`
	OriginalRunID      string             `json:"original_run_id"`
	Workflow           string             `json:"workflow"`
	Job                string             `json:"job"`
	Step               string             `json:"step"`
	Needs              []string           `json:"needs"`
	Nodes              []nativeHandleNode `json:"nodes"`
	journalBytes       int
}

type nativeHandleMember struct {
	run                 *Run
	snapshot            Snapshot
	record, rawSnapshot []byte
	generation          int64
	owner, origin       string
}

// Only this declaration in the original immutable root source selects a scope.
// The generic reusable helper cannot acquire it from application inputs.
func nativeHandleDeclaration(current *HelperCurrentRun, capture *NativePlanCapture, root *nativeHandleMember) (Job, error) {
	fail := func() (Job, error) {
		return Job{}, fmt.Errorf("native handles require an original declared root finalizer")
	}
	if current == nil || capture == nil || root == nil || current.OriginalAction.RunID != current.RootRunID || current.OriginalAction.Workflow != root.run.WorkflowRef {
		return fail()
	}
	raw, ok := capture.ReadFile(root.run.WorkflowRef)
	if !ok {
		return fail()
	}
	w, err := Parse(raw)
	if err != nil {
		return Job{}, err
	}
	j, ok := w.Jobs[current.OriginalAction.JobID]
	if !ok || j.Uses != "" || j.ForEach != nil || j.Repeat != nil || len(j.Needs) == 0 {
		return fail()
	}
	for i, step := range j.Steps {
		if stepID(step, i) != current.OriginalAction.StepID {
			continue
		}
		if step.Protocol != ContainerActionV1 || step.Effect != ActionExternalMutation || step.CallerDeadline != OriginalContextDeadlineV1 || step.NativeHandles != closeDirectNativeHandlesV1 || isStepBlock(step) || hasLifecycle(step) {
			return fail()
		}
		return j, nil
	}
	return fail()
}

func (s *SQLiteStore) nativeHandleMembers(ctx context.Context, root string) (map[string]*nativeHandleMember, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id,record,snapshot,generation,owner,origin_id FROM runs WHERE id=? OR origin_id=? ORDER BY id LIMIT 4097", root, root)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*nativeHandleMember{}
	bytes := 0
	for rows.Next() {
		var id string
		m := &nativeHandleMember{}
		if err = rows.Scan(&id, &m.record, &m.rawSnapshot, &m.generation, &m.owner, &m.origin); err != nil {
			return nil, err
		}
		bytes += len(m.record) + len(m.rawSnapshot)
		if bytes > maxNativeHandleReadBytes {
			return nil, fmt.Errorf("native handle family exceeds byte bound")
		}
		m.run, m.snapshot, err = decodeNativePlanCheckpoint(m.record, m.rawSnapshot, m.generation, m.owner, true)
		if err != nil || m.run.ID != id || m.origin != root || len(out) == 4096 {
			return nil, fmt.Errorf("native handle family differs or exceeds bounds")
		}
		out[id] = m
	}
	return out, rows.Err()
}

// Retain all actual reusable and ordered edges. Latest ChildRunID/Items alone
// omit failed or canceled historical physical children and repeat iterations.
func (s *SQLiteStore) nativeHandleScope(ctx context.Context, current *HelperCurrentRun, capture *NativePlanCapture, members map[string]*nativeHandleMember) (*nativeHandleScope, error) {
	root := members[current.RootRunID]
	declaration, err := nativeHandleDeclaration(current, capture, root)
	if err != nil {
		return nil, err
	}
	edges := map[string]nativeHandleNode{}
	for id, m := range members {
		if m.run.NativePlanSHA != current.NativePlanIdentity {
			return nil, fmt.Errorf("native handle root identity differs")
		}
		if edge := m.snapshot.ReusableInvocation; edge != nil {
			parent := members[edge.ParentRunID]
			if parent == nil || parent.snapshot.Definitions[parent.run.WorkflowRef] == nil {
				return nil, fmt.Errorf("native handle reusable ancestry differs")
			}
			job, ok := parent.snapshot.Definitions[parent.run.WorkflowRef].Jobs[edge.JobID]
			if !ok || job.Uses != m.run.WorkflowRef || edge.Iteration < 1 {
				return nil, fmt.Errorf("native handle reusable source differs")
			}
			edges[id] = nativeHandleNode{edge.ParentRunID, edge.JobID}
		}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT a.run_id,a.job_id,a.record FROM iteration_attempts a JOIN runs r ON r.id=a.run_id WHERE r.id=? OR r.origin_id=? ORDER BY a.run_id,a.job_id,a.item_key,a.number,a.phase LIMIT 8193`, current.RootRunID, current.RootRunID)
	if err != nil {
		return nil, err
	}
	count, readBytes := 0, 0
	for _, member := range members {
		readBytes += len(member.record) + len(member.rawSnapshot)
	}
	journalBytes := 0
	for rows.Next() {
		var parent, job string
		var raw []byte
		var item IterationItemResult
		if err = rows.Scan(&parent, &job, &raw); err == nil {
			journalBytes += len(raw)
			if readBytes+journalBytes > maxNativeHandleReadBytes {
				rows.Close()
				return nil, fmt.Errorf("native handle ordered journals exceed byte bound")
			}
			err = decodeJSONWithNumbers(raw, &item)
		}
		if err != nil {
			rows.Close()
			return nil, err
		}
		count++
		m := members[parent]
		if count > maxNativeHandleRows || m == nil || item.Fingerprint != iterationResultHash(item) || m.snapshot.Definitions[m.run.WorkflowRef] == nil {
			rows.Close()
			return nil, fmt.Errorf("native handle ordered ancestry differs or exceeds bounds")
		}
		declared, ok := m.snapshot.Definitions[m.run.WorkflowRef].Jobs[job]
		if !ok || declared.ForEach == nil || item.ChildID == "" || members[item.ChildID] == nil {
			rows.Close()
			return nil, fmt.Errorf("native handle ordered child is incomplete")
		}
		edge := nativeHandleNode{parent, job}
		if old, ok := edges[item.ChildID]; ok && old != edge {
			rows.Close()
			return nil, fmt.Errorf("native handle child is shared")
		}
		edges[item.ChildID] = edge
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	selected := map[nativeHandleNode]bool{}
	needs := append([]string(nil), declaration.Needs...)
	sort.Strings(needs)
	for _, job := range needs {
		selected[nativeHandleNode{current.RootRunID, job}] = true
	}
	for changed := true; changed; {
		changed = false
		for child, edge := range edges {
			if !selected[edge] {
				continue
			}
			m := members[child]
			w := m.snapshot.Definitions[m.run.WorkflowRef]
			if w == nil {
				return nil, fmt.Errorf("native handle child definition is missing")
			}
			for job := range w.Jobs {
				node := nativeHandleNode{child, job}
				if !selected[node] {
					selected[node] = true
					changed = true
				}
			}
		}
		if len(selected) > maxNativeHandleRows {
			return nil, fmt.Errorf("native handle scope exceeds bounds")
		}
	}
	nodes := make([]nativeHandleNode, 0, len(selected))
	for node := range selected {
		m := members[node.RunID]
		if m == nil {
			return nil, fmt.Errorf("native handle dependency is missing")
		}
		result, ok := m.run.Jobs[node.JobID]
		if !ok || result.ID != node.JobID || !nativeHandleTerminal(result.Status) {
			return nil, fmt.Errorf("native handle dependency subtree is not terminal")
		}
		nodes = append(nodes, node)
	}
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].RunID != nodes[j].RunID {
			return nodes[i].RunID < nodes[j].RunID
		}
		return nodes[i].JobID < nodes[j].JobID
	})
	return &nativeHandleScope{1, current.RootRunID, current.NativePlanIdentity, capture.Identity(), current.OriginalAction.RunID, current.OriginalAction.Workflow, current.OriginalAction.JobID, current.OriginalAction.StepID, needs, nodes, journalBytes}, nil
}

func nativeHandleTerminal(status string) bool {
	return status == RunStatusSucceeded || status == RunStatusFailed || status == RunStatusCanceled || status == RunStatusSkipped
}

func nativeHandleScopeDigest(scope *nativeHandleScope) string {
	raw, _ := json.Marshal(scope)
	return helperNativeSHA(append([]byte("helper-native-handles-scope-v1\x00"), raw...))
}
