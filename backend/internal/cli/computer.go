package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/mcpserver"
)

func newComputerCommand(c *commandContext) *cobra.Command {
	var input string
	cmd := &cobra.Command{
		Use:   "computer <tools|tool-name>",
		Short: "List or call the session's computer-use tools",
		Example: `  ao computer tools
  ao computer list_windows
  ao computer get_window_state --input '{"pid":123,"window_id":456}'`,
		Args: exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if callerSession() == "" {
				return usageError{errors.New("ao computer requires an Orchestrator session")}
			}
			ctx := cmd.Context()
			var out json.RawMessage
			if args[0] == "tools" {
				if cmd.Flags().Changed("input") {
					return usageError{errors.New("computer tools takes no input")}
				}
				if err := c.getJSON(ctx, "computer-use/agent-tools", &out); err != nil {
					return err
				}
			} else {
				fields, err := commandInput(cmd, input)
				if err != nil {
					return err
				}
				if err := c.postJSON(ctx, "computer-use/call", mcpserver.ComputerCall(args[0], fields), &out); err != nil {
					return err
				}
			}
			return writeJSON(cmd.OutOrStdout(), out)
		},
	}
	cmd.Flags().StringVar(&input, "input", "", "Tool arguments as one JSON object, or - to read stdin")
	return markJSON(cmd)
}

// commandInput reads --input as one JSON object.
func commandInput(cmd *cobra.Command, input string) (map[string]any, error) {
	raw := []byte(input)
	if input == "-" {
		const maxInput = 32 << 20
		var err error
		if raw, err = io.ReadAll(io.LimitReader(cmd.InOrStdin(), maxInput+1)); err != nil {
			return nil, err
		}
		if len(raw) > maxInput {
			return nil, usageError{errors.New("--input exceeds 32 MiB")}
		}
	}
	fields := map[string]any{}
	if text := strings.TrimSpace(string(raw)); text != "" {
		decoder := json.NewDecoder(strings.NewReader(text))
		decoder.UseNumber()
		if err := decoder.Decode(&fields); err != nil {
			return nil, usageError{fmt.Errorf("--input must be one JSON object: %w", err)}
		}
		if _, err := decoder.Token(); fields == nil || !errors.Is(err, io.EOF) {
			return nil, usageError{errors.New("--input must be one JSON object, with nothing after it")}
		}
	}
	return fields, nil
}
