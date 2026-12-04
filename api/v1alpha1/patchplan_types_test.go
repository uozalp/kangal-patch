package v1alpha1

import (
	"encoding/json"
	"strings"
	"testing"
)

// The CRD defaults these fields to true and 14, so a zero value must be serialized or the API
// server replaces it, e.g. when auto-update copies a template spec into a child plan.
func TestPatchPlanSpec_zeroValuesSurviveSerialization(t *testing.T) {
	data, err := json.Marshal(PatchPlanSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"respectPDBs":false`) {
		t.Errorf("respectPDBs false was dropped: %s", data)
	}

	data, err = json.Marshal(TalosConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"certExpiryWarningDays":0`) {
		t.Errorf("certExpiryWarningDays 0 was dropped: %s", data)
	}
}
