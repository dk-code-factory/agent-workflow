package workflows

import "encoding/json"

// Only private bound storage carries an independent owner witness. Public Run
// JSON and historical unbound record bytes continue to omit the fence token.
type nativePlanRunJSON Run

type nativePlanRunRecord struct {
	nativePlanRunJSON
	Owner string `json:"native_plan_owner"`
}

func marshalRunRecord(run *Run) ([]byte, error) {
	if run.NativePlanSHA == "" {
		return json.Marshal(run)
	}
	return json.Marshal(nativePlanRunRecord{nativePlanRunJSON: nativePlanRunJSON(*run), Owner: run.Owner})
}

func decodeRunRecord(raw []byte, run *Run) error {
	_, err := decodeRunRecordWithOwnerMarker(raw, run)
	return err
}

func decodeRunRecordWithOwnerMarker(raw []byte, run *Run) (bool, error) {
	hasOwner := nativePlanJSONField(raw, "native_plan_owner")
	if !hasOwner {
		return false, decodeJSONWithNumbers(raw, run)
	}
	record := nativePlanRunRecord{nativePlanRunJSON: nativePlanRunJSON(*run)}
	if err := decodeJSONWithNumbers(raw, &record); err != nil {
		return true, err
	}
	*run = Run(record.nativePlanRunJSON)
	run.Owner = record.Owner
	return true, nil
}
