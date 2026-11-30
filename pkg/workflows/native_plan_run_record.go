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
	if !nativePlanJSONField(raw, "native_plan_owner") {
		return decodeJSONWithNumbers(raw, run)
	}
	record := nativePlanRunRecord{nativePlanRunJSON: nativePlanRunJSON(*run)}
	if err := decodeJSONWithNumbers(raw, &record); err != nil {
		return err
	}
	*run = Run(record.nativePlanRunJSON)
	run.Owner = record.Owner
	return nil
}
