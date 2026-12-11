package routerproto

import (
	"encoding/json"
	"testing"
)

func FuzzDesiredStateValidation(f *testing.F) {
	valid := DesiredStateV1{
		Version:   APIVersion,
		ProjectID: 7,
		Revision:  1,
		Active:    validHTTPTarget(1),
	}
	seed, _ := json.Marshal(valid)
	f.Add(seed)
	f.Add([]byte(`{"version":"cobalt.router/v1","projectId":7,"revision":1,"active":{"kind":"static","staticKey":"../../etc"}}`))
	f.Add([]byte(`not-json`))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			t.Skip()
		}
		var desired DesiredStateV1
		if err := json.Unmarshal(data, &desired); err != nil {
			return
		}
		if err := ValidateDesiredState(desired); err != nil {
			return
		}
		encoded, err := json.Marshal(desired)
		if err != nil {
			t.Fatalf("marshal validated desired state: %v", err)
		}
		var roundTrip DesiredStateV1
		if err := json.Unmarshal(encoded, &roundTrip); err != nil {
			t.Fatalf("unmarshal validated desired state: %v", err)
		}
		if err := ValidateDesiredState(roundTrip); err != nil {
			t.Fatalf("round-tripped state became invalid: %v", err)
		}
	})
}
