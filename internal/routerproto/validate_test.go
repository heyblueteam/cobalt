package routerproto

import (
	"testing"
	"time"
)

func validHTTPTarget(number int) TargetV1 {
	return TargetV1{
		Kind:             TargetHTTP,
		ProjectID:        7,
		ProjectName:      "my-app",
		DeploymentID:     int64(100 + number),
		DeploymentNumber: number,
		Host:             CanonicalGenerationHost("my-app", number),
		Port:             3000,
	}
}

func TestValidateTarget(t *testing.T) {
	validStatic := TargetV1{
		Kind:             TargetStatic,
		ProjectID:        7,
		ProjectName:      "my-app",
		DeploymentID:     105,
		DeploymentNumber: 5,
		StaticKey:        CanonicalStaticKey(7, 105),
	}
	tests := []struct {
		name    string
		target  TargetV1
		wantErr bool
	}{
		{name: "none", target: TargetV1{Kind: TargetNone}},
		{name: "http", target: validHTTPTarget(5)},
		{name: "static", target: validStatic},
		{name: "arbitrary host", target: func() TargetV1 { v := validHTTPTarget(5); v.Host = "attacker"; return v }(), wantErr: true},
		{name: "host with port", target: func() TargetV1 { v := validHTTPTarget(5); v.Host += ":3000"; return v }(), wantErr: true},
		{name: "zero port", target: func() TargetV1 { v := validHTTPTarget(5); v.Port = 0; return v }(), wantErr: true},
		{name: "path traversal", target: func() TargetV1 { v := validStatic; v.StaticKey = "../secret"; return v }(), wantErr: true},
		{name: "static http address", target: func() TargetV1 { v := validStatic; v.Host = "my-app-5-web"; return v }(), wantErr: true},
		{name: "none with identity", target: TargetV1{Kind: TargetNone, ProjectID: 7}, wantErr: true},
		{name: "unknown", target: TargetV1{Kind: "tcp"}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateTarget(test.target)
			if (err != nil) != test.wantErr {
				t.Fatalf("ValidateTarget() error = %v, wantErr %v", err, test.wantErr)
			}
		})
	}
}

func TestValidateTargetAcceptsExistingDockerProjectNameForms(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"123-api", "API", "api_v2", "my.app"} {
		target := validHTTPTarget(5)
		target.ProjectName = name
		target.Host = CanonicalGenerationHost(name, target.DeploymentNumber)
		if err := ValidateTarget(target); err != nil {
			t.Errorf("project name %q: %v", name, err)
		}
	}
}

func TestValidateDesiredState(t *testing.T) {
	deadline := time.Now().Add(time.Minute)
	valid := DesiredStateV1{
		Version:    APIVersion,
		ProjectID:  7,
		Revision:   3,
		Active:     validHTTPTarget(3),
		Candidate:  ptrTarget(validHTTPTarget(4)),
		Drains:     []DrainV1{{ID: "deploy-2", Target: validHTTPTarget(2), HardDeadline: &deadline}},
		DataTokens: []string{"old-token", "new-token"},
	}
	if err := ValidateDesiredState(valid); err != nil {
		t.Fatalf("valid desired state: %v", err)
	}
	noneCandidate := valid
	noneCandidate.Candidate = &TargetV1{Kind: TargetNone}
	if err := ValidateDesiredState(noneCandidate); err != nil {
		t.Fatalf("none candidate: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(*DesiredStateV1)
	}{
		{name: "version", mutate: func(v *DesiredStateV1) { v.Version = "v2" }},
		{name: "zero revision", mutate: func(v *DesiredStateV1) { v.Revision = 0 }},
		{name: "other project", mutate: func(v *DesiredStateV1) { v.Active.ProjectID = 8 }},
		{name: "duplicate drain", mutate: func(v *DesiredStateV1) { v.Drains = append(v.Drains, v.Drains[0]) }},
		{name: "bad drain id", mutate: func(v *DesiredStateV1) { v.Drains[0].ID = "../../x" }},
		{name: "duplicate token", mutate: func(v *DesiredStateV1) { v.DataTokens = []string{"same", "same"} }},
		{name: "newline token", mutate: func(v *DesiredStateV1) { v.DataTokens = []string{"bad\ntoken"} }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			copy := valid
			copy.Drains = append([]DrainV1(nil), valid.Drains...)
			copy.DataTokens = append([]string(nil), valid.DataTokens...)
			candidate := *valid.Candidate
			copy.Candidate = &candidate
			test.mutate(&copy)
			if err := ValidateDesiredState(copy); err == nil {
				t.Fatal("ValidateDesiredState() unexpectedly succeeded")
			}
		})
	}
}

func ptrTarget(target TargetV1) *TargetV1 { return &target }
