package dag

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/f1bonacc1/ebind/cmd/ebctl/internal/cli"
	"github.com/f1bonacc1/ebind/workflow"
)

func newCancelCmd(c *cli.Context) *cobra.Command {
	return &cobra.Command{
		Use:   "cancel <dag-id>",
		Short: "Cancel a running DAG (pending steps marked canceled; exit handlers still run)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := c.Ctx()
			defer cancel()
			wf, err := c.Workflow(ctx)
			if err != nil {
				return err
			}
			if err := c.Confirm(fmt.Sprintf("Cancel DAG %s?", args[0])); err != nil {
				return err
			}
			if err := workflow.Cancel(ctx, wf, args[0]); err != nil {
				return err
			}
			msg := fmt.Sprintf("canceled %s", args[0])
			if meta, _, err := wf.Store.GetMeta(ctx, args[0]); err == nil && meta.Status == workflow.DAGStatusFinalizing {
				if meta.Outcome == workflow.DAGStatusCanceled {
					msg = fmt.Sprintf("canceling %s: exit handlers run once the running steps end, then it is canceled", args[0])
				} else {
					msg = fmt.Sprintf("%s was already finalizing with outcome %s; nothing to cancel", args[0], meta.Outcome)
				}
			}
			return c.Printer.Text(cmd.OutOrStdout(), msg)
		},
	}
}
