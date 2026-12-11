package main

import (
	"fmt"
	"strconv"

	"github.com/heyblueteam/cobalt/internal/output"
	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
	"github.com/spf13/cobra"
)

func newProjectsRouteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "route <name>",
		Short: "Show a project's stable-routing status",
		Args:  cobra.ExactArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			client, err := newClient(cmd)
			if err != nil {
				return err
			}
			status, err := client.GetProjectRoute(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			printProjectRoute(status)
			return nil
		}),
	}
}

func newProjectsMigrateRoutingCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "migrate-routing <name>",
		Short: "Migrate a project to stable routing",
		Long: `Migrates a project's current public route behind its permanent router.

The initial target is derived by the server from the last successful deployment;
it cannot be supplied by the caller. Projects that have never deployed migrate
with no active target.`,
		Args: cobra.ExactArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			client, err := newClient(cmd)
			if err != nil {
				return err
			}
			status, err := client.MigrateProjectRouting(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			printProjectRoute(status)
			return nil
		}),
	}
}

func printProjectRoute(status *cobaltapi.RouteStatus) {
	if output.IsJSON() {
		output.PrintJSON(status)
		return
	}
	candidate := "-"
	if status.Candidate != nil {
		candidate = formatRouteTarget(*status.Candidate)
	}
	routerService := "absent"
	if status.RouterService.Exists {
		routerService = status.RouterService.ID
		if status.RouterService.VIP != "" {
			routerService += " (" + status.RouterService.VIP + ")"
		}
	}
	output.PrintKeyValue(
		[2]string{"Mode", status.Mode},
		[2]string{"Desired revision", strconv.FormatInt(status.DesiredRevision, 10)},
		[2]string{"Observed revision", strconv.FormatInt(status.ObservedRevision, 10)},
		[2]string{"Active", formatRouteTarget(status.Active)},
		[2]string{"Candidate", candidate},
		[2]string{"Router service", routerService},
		[2]string{"Upstream", status.Upstream},
	)
	if len(status.Drains) == 0 {
		return
	}
	output.PrintLines("")
	rows := make([][]string, 0, len(status.Drains))
	for _, drain := range status.Drains {
		rows = append(rows, []string{
			strconv.FormatInt(drain.SwitchRevision, 10),
			drain.State,
			formatRouteTarget(drain.Target),
			fmt.Sprintf("%d/%d", drain.OrdinaryInflight, drain.StreamInflight),
		})
	}
	output.PrintTable([]string{"REVISION", "STATE", "TARGET", "INFLIGHT/STREAM"}, rows)
}

func formatRouteTarget(target cobaltapi.RouteTarget) string {
	switch target.Kind {
	case "http":
		return fmt.Sprintf("http deployment=%d %s:%d", target.DeploymentNumber, target.Host, target.Port)
	case "static":
		return fmt.Sprintf("static deployment=%d %s", target.DeploymentNumber, target.StaticKey)
	default:
		return target.Kind
	}
}
