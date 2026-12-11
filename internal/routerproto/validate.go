package routerproto

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var (
	projectNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	drainIDPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
)

func CanonicalGenerationHost(projectName string, deploymentNumber int) string {
	return projectName + "-" + strconv.Itoa(deploymentNumber) + "-web"
}

func CanonicalStaticKey(projectID, deploymentID int64) string {
	return "projects/" + strconv.FormatInt(projectID, 10) + "/deployments/" + strconv.FormatInt(deploymentID, 10)
}

func ValidateTarget(target TargetV1) error {
	switch target.Kind {
	case TargetNone:
		if target != (TargetV1{Kind: TargetNone}) {
			return errors.New("none target contains identity or address fields")
		}
		return nil
	case TargetHTTP, TargetStatic:
	default:
		return fmt.Errorf("unsupported target kind %q", target.Kind)
	}

	if target.ProjectID <= 0 {
		return errors.New("target project id must be positive")
	}
	if !projectNamePattern.MatchString(target.ProjectName) {
		return errors.New("target project name is not canonical")
	}
	if target.DeploymentID <= 0 || target.DeploymentNumber <= 0 {
		return errors.New("target deployment id and number must be positive")
	}

	if target.Kind == TargetHTTP {
		wantHost := CanonicalGenerationHost(target.ProjectName, target.DeploymentNumber)
		if target.Host != wantHost {
			return fmt.Errorf("target host %q is not canonical; want %q", target.Host, wantHost)
		}
		if target.Port == 0 {
			return errors.New("target port must be in 1..65535")
		}
		if target.StaticKey != "" {
			return errors.New("http target contains a static key")
		}
		return nil
	}

	if target.Host != "" || target.Port != 0 {
		return errors.New("static target contains an http address")
	}
	wantKey := CanonicalStaticKey(target.ProjectID, target.DeploymentID)
	if target.StaticKey != wantKey {
		return fmt.Errorf("static key %q is not canonical; want %q", target.StaticKey, wantKey)
	}
	return nil
}

func ValidateDesiredState(state DesiredStateV1) error {
	if state.Version != APIVersion {
		return fmt.Errorf("unsupported desired-state version %q", state.Version)
	}
	if state.ProjectID <= 0 {
		return errors.New("desired project id must be positive")
	}
	if state.Revision == 0 {
		return errors.New("desired revision must be positive")
	}
	if err := validateProjectTarget(state.ProjectID, state.Active); err != nil {
		return fmt.Errorf("active: %w", err)
	}
	if state.Candidate != nil {
		if err := validateProjectTarget(state.ProjectID, *state.Candidate); err != nil {
			return fmt.Errorf("candidate: %w", err)
		}
	}

	seenDrainIDs := make(map[string]struct{}, len(state.Drains))
	for i, drain := range state.Drains {
		if !drainIDPattern.MatchString(drain.ID) {
			return fmt.Errorf("drain %d has invalid id", i)
		}
		if _, exists := seenDrainIDs[drain.ID]; exists {
			return fmt.Errorf("duplicate drain id %q", drain.ID)
		}
		seenDrainIDs[drain.ID] = struct{}{}
		if drain.Target.Kind == TargetNone {
			return fmt.Errorf("drain %q target cannot be none", drain.ID)
		}
		if err := validateProjectTarget(state.ProjectID, drain.Target); err != nil {
			return fmt.Errorf("drain %q: %w", drain.ID, err)
		}
	}

	if len(state.DataTokens) > 8 {
		return errors.New("desired state has more than 8 data tokens")
	}
	seenTokens := make(map[string]struct{}, len(state.DataTokens))
	for _, token := range state.DataTokens {
		if token == "" || len(token) > 4096 || strings.TrimSpace(token) != token || strings.ContainsAny(token, "\r\n\x00") {
			return errors.New("desired state contains an invalid data token")
		}
		if _, exists := seenTokens[token]; exists {
			return errors.New("desired state contains duplicate data tokens")
		}
		seenTokens[token] = struct{}{}
	}
	return nil
}

func ValidateCachedState(state CachedStateV1) error {
	if state.Version != APIVersion {
		return fmt.Errorf("unsupported cached-state version %q", state.Version)
	}
	if state.ProjectID <= 0 || state.Revision == 0 {
		return errors.New("cached project id and revision must be positive")
	}
	if err := validateProjectTarget(state.ProjectID, state.Active); err != nil {
		return fmt.Errorf("cached active: %w", err)
	}
	return nil
}

func validateProjectTarget(projectID int64, target TargetV1) error {
	if err := ValidateTarget(target); err != nil {
		return err
	}
	if target.Kind != TargetNone && target.ProjectID != projectID {
		return fmt.Errorf("target project id %d does not match desired project %d", target.ProjectID, projectID)
	}
	return nil
}
