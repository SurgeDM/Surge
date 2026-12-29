package cmd

import (
	"encoding/json"

	"github.com/SurgeDM/Surge/internal/config"
	"github.com/spf13/cobra"
)

func init() {
	command := &cobra.Command{
		Use:   "keymap",
		Short: "Show missing keybindings",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			write, err := cmd.Flags().GetBool("write")
			if err != nil {
				return err
			}
			missing, err := config.MissingKeyBindings(write)
			if err != nil {
				return err
			}
			if write {
				return nil
			}
			encoder := json.NewEncoder(cmd.OutOrStdout())
			encoder.SetIndent("", "  ")
			return encoder.Encode(missing)
		},
	}
	command.Flags().BoolP("write", "w", false, "Add missing keybindings to keymap.json")
	configCmd.AddCommand(command)
}
