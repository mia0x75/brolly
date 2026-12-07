package cmd

import (
	"fmt"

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
	return &cobra.Command{
		Use:               refreshCmdName,
		Short:             "Reload blocking configuration",
		RunE:              refreshList,
		PersistentPreRunE: initConfigPreRun,
	}
}

func refreshList(cmd *cobra.Command, _ []string) error {
	client, err := newAPIClient()
	if err != nil {
		return err
	}

	resp, err := client.ListRefreshWithResponse(cmd.Context())
	if err != nil {
		return fmt.Errorf("can't execute %w", err)
	}

	return printOkOrError(resp, string(resp.Body))
}
