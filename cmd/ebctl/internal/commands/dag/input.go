package dag

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/f1bonacc1/ebind/cmd/ebctl/internal/cli"
	"github.com/f1bonacc1/ebind/workflow"
)

func newInputCmd(c *cli.Context) *cobra.Command {
	var raw bool
	cmd := &cobra.Command{
		Use:   "input <dag-id>",
		Short: "Show the input a DAG was submitted with (WithInput)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := c.Ctx()
			defer cancel()
			wf, err := c.Workflow(ctx)
			if err != nil {
				return err
			}
			data, err := workflow.GetInputRaw(ctx, wf, args[0])
			switch {
			case errors.Is(err, workflow.ErrInputNotFound):
				return fmt.Errorf("DAG %s was submitted without an input", args[0])
			case err != nil:
				return err
			}
			return writeInput(cmd.OutOrStdout(), data, raw, c.Printer.Name() == "json")
		},
	}
	cmd.Flags().BoolVar(&raw, "raw", false, "write the input bytes verbatim (no newline)")
	return cmd
}

// writeInput writes a DAG's input: verbatim with raw, on one line for the
// json printer, indented otherwise.
func writeInput(w io.Writer, data []byte, raw, compact bool) error {
	if raw {
		_, err := w.Write(data)
		return err
	}
	var buf bytes.Buffer
	var err error
	if compact {
		err = json.Compact(&buf, data)
	} else {
		err = json.Indent(&buf, data, "", "  ")
	}
	if err != nil {
		// Not JSON (written by something other than WithInput): show it as is.
		buf.Reset()
		buf.Write(data)
	}
	buf.WriteByte('\n')
	_, err = w.Write(buf.Bytes())
	return err
}
