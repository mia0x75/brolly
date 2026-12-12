package cmd

import (
	"fmt"
	"time"

	"github.com/spf13/cobra"
)

const refreshCmdName = "refresh"

// NewListsCommand creates new command instance
func NewListsCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "lists",
		Short: "lists operations",
	}

	c.AddCommand(newRefreshCommand())

	return c
}

func newRefreshCommand() *cobra.Command {
	c := &cobra.Command{
		Use:               refreshCmdName,
		Short:             "Reload blocking configuration",
		RunE:              refreshList,
		PersistentPreRunE: initManagementPreRun,
	}
	configureManagementCommand(c)

	return c
}

func refreshList(cmd *cobra.Command, _ []string) error {
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	client.httpClient.Timeout = 2 * time.Minute

	resp, err := client.ListRefreshWithResponse(cmd.Context())
	if err != nil {
		return fmt.Errorf("can't execute %w", err)
	}

	return printOkOrError(resp)
}
