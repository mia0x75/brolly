package cmd

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/mia0x75/brolly/api"
	"github.com/mia0x75/brolly/log"
	"github.com/spf13/cobra"
)

func newBlockingCommand() *cobra.Command {
	c := &cobra.Command{
		Use:               "blocking",
		Aliases:           []string{"block"},
		Short:             "Control status of blocking resolver",
		PersistentPreRunE: initManagementPreRun,
	}
	c.AddCommand(&cobra.Command{
		Use:     "enable",
		Args:    cobra.NoArgs,
		Aliases: []string{"on"},
		Short:   "Enable blocking",
		RunE:    enableBlocking,
	})

	disableCommand := &cobra.Command{
		Use:     "disable",
		Aliases: []string{"off"},
		Args:    cobra.NoArgs,
		Short:   "Disable blocking for certain duration",
		RunE:    disableBlocking,
	}
	disableCommand.Flags().DurationP("duration", "d", 0, "duration, for example 5m or 30s")
	disableCommand.Flags().StringArrayP("groups", "g", []string{}, "blocking groups to disable")
	c.AddCommand(disableCommand)

	c.AddCommand(&cobra.Command{
		Use:   "status",
		Args:  cobra.NoArgs,
		Short: "Print the status of blocking resolver",
		RunE:  statusBlocking,
	})

	configureManagementCommand(c)

	return c
}

func enableBlocking(cmd *cobra.Command, _ []string) error {
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}

	resp, err := client.EnableBlockingWithResponse(cmd.Context())
	if err != nil {
		return fmt.Errorf("can't execute %w", err)
	}

	return printOkOrError(resp)
}

func disableBlocking(cmd *cobra.Command, _ []string) error {
	duration, _ := cmd.Flags().GetDuration("duration")
	groups, _ := cmd.Flags().GetStringArray("groups")

	durationString := duration.String()
	groupsString := strings.Join(groups, ",")

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}

	resp, err := client.DisableBlockingWithResponse(cmd.Context(), &api.DisableBlockingParams{
		Duration: &durationString,
		Groups:   &groupsString,
	})
	if err != nil {
		return fmt.Errorf("can't execute %w", err)
	}

	return printOkOrError(resp)
}

func statusBlocking(cmd *cobra.Command, _ []string) error {
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}

	resp, err := client.BlockingStatusWithResponse(cmd.Context())
	if ctxErr := cmd.Context().Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		return fmt.Errorf("can't execute %w", err)
	}

	if resp.StatusCode() != http.StatusOK {
		return fmt.Errorf("response NOK, Status: %s", resp.Status())
	}

	if resp.JSON200 == nil {
		return fmt.Errorf("can't read blocking status: expected a JSON response, got %q", resp.ContentType())
	}

	if resp.JSON200.Enabled {
		log.Log().Info("blocking enabled")
	} else {
		var groupNames string
		if resp.JSON200.DisabledGroups != nil {
			groupNames = strings.Join(*resp.JSON200.DisabledGroups, "; ")
		}

		if resp.JSON200.AutoEnableInSec == nil || *resp.JSON200.AutoEnableInSec == 0 {
			log.Log().Info("blocking disabled for groups: " + groupNames)
		} else {
			log.Log().Info(fmt.Sprintf(
				"blocking disabled for groups: '%s', for %d seconds",
				groupNames,
				*resp.JSON200.AutoEnableInSec,
			))
		}
	}

	return nil
}
