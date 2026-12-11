package cobaltfile

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
)

// Validate runs every semantic check on cf. It assumes applyDefaults has
// already run (Parse calls it; manually-constructed Cobaltfiles can call
// applyDefaults via the unexported method or rely on Default()).
func (cf *Cobaltfile) Validate() error {
	if cf.Version != SupportedVersion {
		return fmt.Errorf(
			"cobaltfile: unsupported version %q (cobalt v1 only supports %q)",
			cf.Version, SupportedVersion,
		)
	}

	for name, s := range cf.Services {
		if err := validateService(name, s); err != nil {
			return err
		}
	}

	// Hook services have additional requirements that depend on the service
	// name, not just its shape.
	for _, hook := range []string{HookDeployStartBefore, HookDeployStartAfter} {
		if s, ok := cf.Services[hook]; ok {
			if s.Type != TypeCommand {
				return fmt.Errorf(
					"cobaltfile: service %q must be type=command (got %q)",
					hook, s.Type,
				)
			}
			if strings.TrimSpace(s.Command) == "" {
				return fmt.Errorf("cobaltfile: service %q requires a command", hook)
			}
		}
	}

	// Image-reference validation: intentionally none. We don't require
	// `s.Image` to be a key in `cf.Images` — that would reject pre-built
	// docker registry references (e.g. `redis/redis-stack:7.4.0-v8`,
	// `postgres:14-alpine`) which disco supports and many real
	// cobaltfiles rely on. Matches disco's resolution in
	// utils/docker.py:1218-1228: "in disco_file.images? build it. else?
	// docker pull it." The builder makes the same distinction. A bogus
	// pre-built ref surfaces as a `docker pull` failure at deploy time,
	// which is loud and well-localized — better than a parser error
	// blocking valid cobaltfiles.
	//
	// `s.Image` being empty is also fine here: applyDefaults() always
	// backfills it with `DefaultImageName` for services that need an
	// image, so we never see empty in practice.

	return nil
}

func validateService(name string, s Service) error {
	if name == "" {
		return errors.New("cobaltfile: service name must not be empty")
	}
	if !s.Type.IsValid() {
		return fmt.Errorf(
			"cobaltfile: service %q has invalid type %q (want one of: container, static, generator, command, cron)",
			name, s.Type,
		)
	}
	if s.Port < 1 || s.Port > 65535 {
		return fmt.Errorf("cobaltfile: service %q port %d out of range 1-65535", name, s.Port)
	}
	if s.Timeout < 0 {
		return fmt.Errorf("cobaltfile: service %q timeout %d must be non-negative", name, s.Timeout)
	}
	if s.MinReplicas < 0 {
		return fmt.Errorf("cobaltfile: service %q minReplicas %d must be non-negative", name, s.MinReplicas)
	}
	if s.MinReplicas > 0 && s.Type != TypeContainer {
		return fmt.Errorf("cobaltfile: service %q minReplicas only valid for type=container (got %q)", name, s.Type)
	}
	if err := validatePublicPath(s.PublicPath); err != nil {
		return fmt.Errorf("cobaltfile: service %q publicPath: %w", name, err)
	}
	if s.StopFirst {
		if s.Type != TypeContainer {
			return fmt.Errorf("cobaltfile: service %q stopFirst only valid for type=container (got %q)", name, s.Type)
		}
		// A publicly-routed web service already has zero-downtime cutover
		// (Caddy swap + grace generation); stopFirst would defeat it and
		// serve 502s during every deploy.
		if name == "web" && !s.ExposedInternally {
			return fmt.Errorf("cobaltfile: service %q is publicly routed; stopFirst would break zero-downtime cutover (allowed with exposedInternally: true)", name)
		}
	}
	if s.Type == TypeCron {
		if err := validateCronSchedule(s.Schedule); err != nil {
			return fmt.Errorf("cobaltfile: service %q schedule: %w", name, err)
		}
		if strings.TrimSpace(s.Command) == "" {
			return fmt.Errorf("cobaltfile: cron service %q requires a command", name)
		}
	}
	for i, p := range s.PublishedPorts {
		if p.PublishedAs < 1 || p.PublishedAs > 65535 {
			return fmt.Errorf(
				"cobaltfile: service %q publishedPorts[%d].publishedAs %d out of range",
				name, i, p.PublishedAs,
			)
		}
		if p.FromContainerPort < 1 || p.FromContainerPort > 65535 {
			return fmt.Errorf(
				"cobaltfile: service %q publishedPorts[%d].fromContainerPort %d out of range",
				name, i, p.FromContainerPort,
			)
		}
		switch p.Protocol {
		case "tcp", "udp", "sctp":
		default:
			return fmt.Errorf(
				"cobaltfile: service %q publishedPorts[%d].protocol %q must be tcp, udp, or sctp",
				name, i, p.Protocol,
			)
		}
	}
	for i, v := range s.Volumes {
		if strings.TrimSpace(v.Name) == "" {
			return fmt.Errorf("cobaltfile: service %q volumes[%d].name is required", name, i)
		}
		if !strings.HasPrefix(v.DestinationPath, "/") {
			return fmt.Errorf(
				"cobaltfile: service %q volumes[%d].destinationPath %q must be absolute",
				name, i, v.DestinationPath,
			)
		}
	}
	if s.Health != nil && strings.TrimSpace(s.Health.Command) == "" {
		return fmt.Errorf("cobaltfile: service %q health.command is required when health is set", name)
	}
	if err := validateExtraSwarmParams(s.ExtraSwarmParams); err != nil {
		return fmt.Errorf("cobaltfile: service %q extraSwarmParams: %w", name, err)
	}
	return nil
}

func validateExtraSwarmParams(value string) error {
	// These flags escape Cobalt's project ownership boundary. In particular,
	// allowing --secret lets a project mount another project's predictable
	// router credentials, while labels can make resources evade cleanup.
	for _, token := range strings.Fields(value) {
		flag, _, _ := strings.Cut(token, "=")
		switch flag {
		case "--secret", "--config", "--mount", "--network", "--label", "-l", "--container-label", "--name":
			return fmt.Errorf("flag %q is managed by Cobalt and is not allowed", flag)
		}
	}
	return nil
}

func validatePublicPath(value string) error {
	if value == "" || strings.TrimSpace(value) == "" {
		return errors.New("must not be empty")
	}
	if strings.Contains(value, `\`) {
		return errors.New("must use forward slashes")
	}
	isDrivePath := len(value) >= 2 && value[1] == ':' &&
		((value[0] >= 'A' && value[0] <= 'Z') || (value[0] >= 'a' && value[0] <= 'z'))
	if strings.HasPrefix(value, "/") || isDrivePath {
		return errors.New("must be relative")
	}
	if strings.ContainsRune(value, '\x00') {
		return errors.New("must not contain NUL")
	}
	clean := path.Clean(value)
	if clean == "." {
		return errors.New("must identify a directory below the project root")
	}
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return errors.New("must not traverse outside the project root")
	}
	if clean != value {
		return fmt.Errorf("must be a clean slash path (want %q)", clean)
	}
	return nil
}

// cronField matches a single field of a 5-field cron expression.
//
// Accepts: *, */N, N, N-M, comma-separated lists of any of the above.
// This is intentionally permissive — the actual scheduler will do the
// authoritative parse; here we just reject obvious garbage.
var cronField = regexp.MustCompile(`^(\*|\*/\d+|\d+(-\d+)?(/\d+)?)(,(\*|\*/\d+|\d+(-\d+)?(/\d+)?))*$`)

func validateCronSchedule(s string) error {
	parts := strings.Fields(s)
	if len(parts) != 5 {
		return fmt.Errorf("must have 5 fields (got %d): %q", len(parts), s)
	}
	for i, p := range parts {
		if !cronField.MatchString(p) {
			return fmt.Errorf("field %d invalid: %q", i+1, p)
		}
	}
	return nil
}
